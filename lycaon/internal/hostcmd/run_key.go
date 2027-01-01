package hostcmd

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"sort"

	lyexec "github.com/lycaon/lycaon/internal/exec"
)

type executionKeyInput struct {
	ProjectDir  string                  `json:"project_dir"`
	ProfileID   string                  `json:"profile_id"`
	Stages      []lyexec.Stage          `json:"stages"`
	Env         []executionKeyEnv       `json:"env,omitempty"`
	Redirect    executionKeyRedirect    `json:"redirect,omitempty"`
	Confinement executionKeyConfinement `json:"confinement,omitempty"`
	// PathExtra changes which program an unqualified name resolves to, so two
	// requests that differ only here are not the same execution.
	PathExtra []string `json:"path_extra,omitempty"`
	// ServiceEnv selects the endpoint a service's client reaches.
	ServiceEnv []string `json:"service_env,omitempty"`
}

type executionKeyEnv struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type executionKeyRedirect struct {
	Files []executionKeyFile `json:"files,omitempty"`
}

type executionKeyFile struct {
	Path     string `json:"path"`
	Resolved string `json:"resolved"`
}

type executionKeyConfinement struct {
	Roots     []string `json:"roots,omitempty"`
	ReadRoots []string `json:"read_roots,omitempty"`
	Network   int      `json:"network,omitempty"`
	Browser   bool     `json:"browser,omitempty"`
}

// ExecutionKey returns a stable identity for one logical command execution request.
// It includes command inputs and the effective confinement boundary while excluding
// per-call proxy addresses and attribution tokens.
func ExecutionKey(req Request) string {
	in := executionKeyInput{
		ProjectDir: req.ProjectDir,
		ProfileID:  req.ProfileID,
		Stages:     append([]lyexec.Stage(nil), req.Stages...),
		PathExtra:  append([]string(nil), req.PathExtra...),
		ServiceEnv: append([]string(nil), req.ServiceEnv...),
	}
	keys := make([]string, 0, len(req.InlineEnv))
	for key := range req.InlineEnv {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		in.Env = append(in.Env, executionKeyEnv{Key: key, Value: req.InlineEnv[key]})
	}
	if req.Redirect != nil {
		paths := make([]string, 0, len(req.Redirect.Files))
		for path := range req.Redirect.Files {
			paths = append(paths, path)
		}
		sort.Strings(paths)
		for _, path := range paths {
			loc := req.Redirect.Files[path]
			in.Redirect.Files = append(in.Redirect.Files, executionKeyFile{Path: path, Resolved: filepath.Join(loc.Root, loc.Rel)})
		}
	}
	if req.Launch.Confinement != nil {
		in.Confinement = executionKeyConfinement{
			Roots:     append([]string(nil), req.Launch.Confinement.Roots...),
			ReadRoots: append([]string(nil), req.Launch.Confinement.ReadRoots...),
			Network:   int(req.Launch.Confinement.Network), Browser: req.Launch.Confinement.Browser,
		}
		sort.Strings(in.Confinement.Roots)
		sort.Strings(in.Confinement.ReadRoots)
	}
	raw, err := json.Marshal(in)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
