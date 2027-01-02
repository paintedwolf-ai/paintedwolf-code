package detectionpack

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

const (
	localRegistry  = "http://127.0.0.1:4873"
	remoteRegistry = "https://registry.example.test"
)

// npmSources is every place a registry can be named for one publish.
type npmSources struct {
	option, own, environment, project string
	scoped                            bool
	scopeOwn, scopeProject            string
}

// chosen is the registry a client uses. Older clients let publishConfig replace
// the command-line option. Empty means nothing visible settles it.
func (s npmSources) chosen(older bool) string {
	if s.scoped {
		if s.scopeOwn != "" {
			return s.scopeOwn
		}
		return s.scopeProject
	}
	if older && s.own != "" {
		return s.own
	}
	for _, registry := range []string{s.option, s.own, s.environment, s.project} {
		if registry != "" {
			return registry
		}
	}
	return npmPublicRegistry
}

// A publish is local only where every client would use a local registry, over
// each combination of places that can name one.
func TestNpmPublishIsLocalOnlyWhereEveryClientStaysLocal(t *testing.T) {
	t.Parallel()
	registries := []string{"", localRegistry, remoteRegistry}
	local, asked := 0, 0
	check := func(sources npmSources) {
		dir := t.TempDir()
		name, publishConfig, npmrc := "acme", map[string]string{}, ""
		if sources.scoped {
			name = "@acme/tool"
		}
		for key, value := range map[string]string{"registry": sources.own, "@acme:registry": sources.scopeOwn} {
			if value != "" {
				publishConfig[key] = value
			}
		}
		for key, value := range map[string]string{"registry": sources.project, "@acme:registry": sources.scopeProject} {
			if value != "" {
				npmrc += key + " = " + value + "\n"
			}
		}
		manifest, err := json.Marshal(map[string]any{"name": name, "publishConfig": publishConfig})
		testutil.FailErr(t, "encode package.json", err)
		testutil.FailErr(t, "write package.json", os.WriteFile(filepath.Join(dir, "package.json"), manifest, 0o600))
		testutil.FailErr(t, "write .npmrc", os.WriteFile(filepath.Join(dir, ".npmrc"), []byte(npmrc), 0o600))
		command := "npm publish"
		if sources.option != "" {
			command += " --registry " + sources.option
		}
		args := map[string]any{"command": command}
		if sources.environment != "" {
			args["env"] = map[string]any{"npm_config_registry": sources.environment}
		}
		got := ResolveEffectReach("command", args, dir, []string{dir})
		staysLocal := sources.chosen(false) == localRegistry && sources.chosen(true) == localRegistry
		if got == EffectReachLocal && !staysLocal {
			t.Errorf("%+v is local, but a client would use %q or %q", sources, sources.chosen(false), sources.chosen(true))
		}
		if staysLocal {
			local++
			// publishConfig.registry beside a scope's registry is settled by the client in use.
			if got != EffectReachLocal && (!sources.scoped || sources.own != remoteRegistry) {
				t.Errorf("%+v = %q, want local", sources, got)
			}
		} else {
			asked++
		}
	}
	for _, option := range registries {
		for _, own := range registries {
			for _, environment := range registries {
				for _, project := range registries {
					check(npmSources{option: option, own: own, environment: environment, project: project})
				}
			}
			for _, scopeOwn := range registries {
				for _, scopeProject := range registries {
					check(npmSources{option: option, own: own, scoped: true, scopeOwn: scopeOwn, scopeProject: scopeProject})
				}
			}
		}
	}
	if local == 0 || asked == 0 {
		t.Fatalf("%d local and %d other combinations, want both", local, asked)
	}
}

// The package and configuration a publish uses follow the directory and
// environment that its own command line leaves it.
func TestNpmPublishReadsThePackageItRunsOn(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	write := func(path, content string) {
		t.Helper()
		path = filepath.Join(project, path)
		testutil.FailErr(t, "make folder", os.MkdirAll(filepath.Dir(path), 0o755))
		testutil.FailErr(t, "write "+path, os.WriteFile(path, []byte(content), 0o600))
	}
	write("package.json", `{"name":"root"}`)
	write(".npmrc", "registry="+localRegistry+"\n")
	write("public/package.json", `{"name":"public"}`)
	write("private/package.json", `{"name":"private"}`)
	write("private/.npmrc", "registry="+localRegistry+"\n")
	for _, test := range []struct {
		command, cwd string
		local        bool
	}{
		{command: "npm publish", local: true},
		{command: "npm publish --tag next --access=public", local: true},
		{command: "npm publish --dry-run --no-git-checks ./private", local: true},
		{command: "npm publish --unlisted private"},
		{command: "npm publish --unlisted=private", local: true},
		{command: "npm unpublish root@1.0.0", local: true},
		{command: "npm publish", cwd: "public"},
		{command: "npm publish", cwd: "private", local: true},
		{command: "cd public && npm publish"},
		{command: "cd private && npm publish", local: true},
		{command: "(cd public; npm publish)"},
		{command: "cd private && npm publish && cd ../public && npm publish"},
		{command: `bash -c "cd public && npm publish"`},
		{command: "npm publish ./release.tgz"},
		{command: "npm publish --prefix public"},
		{command: "npm publish --workspaces"},
		{command: "npm run publish"},
		{command: "export npm_config_registry=" + remoteRegistry + "; npm publish"},
		{command: "npm_config_registry=" + remoteRegistry + " npm publish"},
		{command: "npm_config_registry=" + localRegistry + " npm publish", cwd: "public", local: true},
		{command: "sudo npm publish"},
		{command: "npm pkg set publishConfig.registry=" + remoteRegistry + " && npm publish"},
		{command: "npm publish --registry " + localRegistry + " --registry " + remoteRegistry},
		{command: "yarn publish"},
		{command: "pnpm publish --registry " + localRegistry, local: true},
	} {
		args := map[string]any{"command": test.command}
		if test.cwd != "" {
			args["cwd"] = test.cwd
		}
		if got := ResolveEffectReach("command", args, project, []string{project}); (got == EffectReachLocal) != test.local {
			t.Errorf("%q in %q = %q, want local %v", test.command, test.cwd, got, test.local)
		}
	}
}

// An endpoint in the environment counts for the program and service that read it.
func TestEnvironmentEndpointAppliesToTheProgramAndServiceThatReadIt(t *testing.T) {
	t.Parallel()
	const local, remote = "http://localhost:4566", "https://storage.example.test"
	endpoints := []string{"", local, remote}
	for _, general := range endpoints {
		for _, storage := range endpoints {
			for _, identity := range endpoints {
				env := map[string]any{}
				for name, value := range map[string]string{"AWS_ENDPOINT_URL": general, "AWS_ENDPOINT_URL_S3": storage, "AWS_ENDPOINT_URL_IAM": identity} {
					if value != "" {
						env[name] = value
					}
				}
				for command, own := range map[string]string{
					"aws s3 rb s3://bucket": storage, "aws s3api delete-bucket --bucket bucket": storage,
					"aws iam delete-user --user-name name": identity,
				} {
					used := own
					if used == "" {
						used = general
					}
					got := ResolveEffectReach("command", map[string]any{"command": command, "env": env}, "/project", nil)
					var names, values []string
					for key, value := range env {
						names = append(names, key)
						values = append(values, value.(string))
					}
					stage := ResolveEffectReach("command", map[string]any{"command": command, "environment_names": names, "environment_values": values}, "/project", nil)
					if stage != got {
						t.Errorf("%s with %v: installed stage %q, declared %q", command, env, stage, got)
					}
					// A remote endpoint for another service may leave the reach unproven.
					settled := general != remote && storage != remote && identity != remote
					if (got == EffectReachLocal && used != local) || (got != EffectReachLocal && used == local && settled) {
						t.Errorf("%s with %v = %q, but it uses %q", command, env, got, used)
					}
				}
			}
		}
	}
	env := map[string]any{"AWS_ENDPOINT_URL": local, "LOCALSTACK_HOST": "localhost:4566"}
	for _, command := range []string{
		"npm publish", "terraform destroy", "gh release delete v1", "kubectl delete namespace shop",
		"AWS_ENDPOINT_URL=" + remote + " aws s3 rb s3://bucket", "unset AWS_ENDPOINT_URL; aws s3 rb s3://bucket",
		"env -u AWS_ENDPOINT_URL aws s3 rb s3://bucket", "AWS_IGNORE_CONFIGURED_ENDPOINT_URLS=true aws s3 rb s3://bucket",
		"aws --endpoint-url " + local + " s3 rb s3://bucket --endpoint-url " + remote,
		fmt.Sprintf("aws --endpoint-url %s s3 rb s3://bucket && aws --endpoint-url %s s3 rb s3://bucket", local, remote),
	} {
		if got := ResolveEffectReach("command", map[string]any{"command": command, "env": env}, "/project", nil); got == EffectReachLocal {
			t.Errorf("%q is local", command)
		}
	}
}

func TestEveryApplicableEndpointMustBeLocal(t *testing.T) {
	project := t.TempDir()
	testutil.FailErr(t, "write package", os.WriteFile(filepath.Join(project, "package.json"), []byte("{\"name\":\"example\"}"), 0600))
	for _, tc := range []struct{ command, a, b string }{
		{"npm publish", "npm_config_registry", "NPM_CONFIG_REGISTRY"},
		{"aws s3api delete-bucket --bucket example", "AWS_ENDPOINT_URL_S3", "AWS_ENDPOINT_URL_S3API"},
	} {
		for _, a := range []string{localRegistry, remoteRegistry} {
			for _, b := range []string{localRegistry, remoteRegistry} {
				for _, args := range []map[string]any{
					{"command": tc.command, "env": map[string]string{tc.a: a, tc.b: b}},
					{"command": tc.command, "environment_names": []string{tc.b, tc.a}, "environment_values": []string{b, a}},
				} {
					if got := ResolveEffectReach("command", args, project, []string{project}); (got == EffectReachLocal) != (a == localRegistry && b == localRegistry) {
						t.Errorf("classified %v as %s", args, got)
					}
				}
			}
		}
	}
}
