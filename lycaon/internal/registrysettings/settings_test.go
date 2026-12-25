package registrysettings

import (
	"errors"
	"reflect"
	"testing"
)

func TestSettingsNameRegistriesWithoutSignIns(t *testing.T) {
	const want = "https://packages.example.test/simple/"
	scoped := Settings{Default: want, Scopes: map[string]string{"@acme": "https://acme.example.test/"}}
	readers := map[string]struct {
		read func([]byte) (Settings, error)
		raw  string
		want Settings
	}{
		"npmrc":  {ParseNpmrc, "; note\nregistry = \"https://user:secret@Packages.example.test/simple\"\n//packages.example.test/simple/:_authToken=${TOKEN}\n@acme:registry=https://acme.example.test\n", scoped},
		"yarnrc": {ParseYarnrc, "npmRegistryServer: https://user:secret@packages.example.test/simple/\nnpmAuthToken: secret\nnpmScopes:\n  acme:\n    npmRegistryServer: https://acme.example.test\n", scoped},
		"bunfig": {ParseBunfig, "[install]\nregistry = { url = \"https://packages.example.test/simple\", token = \"secret\" }\n[install.scopes]\nacme = \"https://acme.example.test/\"\n", scoped},
		"pip":    {ParsePipConfig, "[global]\nindex_url: https://user:secret@packages.example.test/simple/\nextra-index-url =\n    https://acme.example.test/\n    https://more.example.test/\n[freeze]\nindex-url = https://ignored.example.test/\n", Settings{Default: want, Extra: []string{"https://acme.example.test/", "https://more.example.test/"}}},
	}
	for name, test := range readers {
		t.Run(name, func(t *testing.T) {
			got, err := test.read([]byte(test.raw))
			if err != nil || !reflect.DeepEqual(got, test.want) {
				t.Fatalf("settings = %+v, %v; want %+v", got, err, test.want)
			}
		})
	}
}

func TestSettingsInAnUnreadFormAreAnError(t *testing.T) {
	cases := map[string]struct {
		read func([]byte) (Settings, error)
		raw  string
		want SettingsProblem
	}{
		"npmrc variable address": {ParseNpmrc, "registry=${REGISTRY}", ProblemVariable},
		"npmrc variable key":     {ParseNpmrc, "${KEY}=https://packages.example.test/", ProblemVariable},
		"npmrc no address":       {ParseNpmrc, "@acme:registry=packages", ProblemAddress},
		"npmrc section":          {ParseNpmrc, "[section]\nregistry=https://packages.example.test/", ProblemFormat},
		"yarnrc variable":        {ParseYarnrc, "npmRegistryServer: ${REGISTRY}", ProblemVariable},
		"yarnrc broken":          {ParseYarnrc, "npmRegistryServer: [\n", ProblemFormat},
		"bunfig number":          {ParseBunfig, "[install]\nregistry = 4\n", ProblemAddress},
		"bunfig broken":          {ParseBunfig, "[install\n", ProblemFormat},
		"pip two defaults":       {ParsePipConfig, "[global]\nindex-url = https://a.example.test/\n[install]\nindex-url = https://b.example.test/\n", ProblemSeveral},
		"pip folder":             {ParsePipConfig, "[global]\nfind-links = ./wheels\n", ProblemAddress},
		"pip open section":       {ParsePipConfig, "[global\nindex-url = https://a.example.test/\n", ProblemFormat},
		"pip broken":             {ParsePipConfig, "[global]\nindex-url\n", ProblemFormat},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			if got, err := test.read([]byte(test.raw)); !errors.Is(err, test.want) {
				t.Fatalf("settings = %+v, %v; want %v", got, err, test.want)
			}
		})
	}
}
