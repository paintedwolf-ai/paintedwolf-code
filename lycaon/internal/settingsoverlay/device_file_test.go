package settingsoverlay_test

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
)

func decodeWords(data []byte) (map[string]string, error) {
	var words map[string]string
	return words, yaml.Unmarshal(data, &words)
}

func openWords(t *testing.T, path string) *settingsoverlay.DeviceFile[map[string]string] {
	t.Helper()
	file, err := settingsoverlay.OpenDeviceFile(path, decodeWords)
	testutil.FailErr(t, "open", err)
	return file
}

func words(file *settingsoverlay.DeviceFile[map[string]string]) map[string]string {
	if value := file.Load(); value != nil {
		return *value
	}
	return nil
}

func addWord(key, value string, meanwhile func()) func(*map[string]string) (*map[string]string, error) {
	return func(current *map[string]string) (*map[string]string, error) {
		next := map[string]string{key: value}
		if current != nil {
			maps.Copy(next, *current)
		}
		meanwhile()
		return &next, nil
	}
}

// What another program does to the file counts at the next use, and a save
// keeps it even when it came after the save had read the file.
func TestADeviceFileFollowsEveryOtherWriter(t *testing.T) {
	t.Parallel()
	for name, write := range map[string]func(path, text string) error{
		"in place": func(path, text string) error { return os.WriteFile(path, []byte(text), 0o600) },
		"by rename": func(path, text string) error {
			if err := os.WriteFile(path+".other", []byte(text), 0o600); err != nil {
				return err
			}
			return os.Rename(path+".other", path)
		},
	} {
		for _, existed := range []bool{false, true} {
			t.Run(name+map[bool]string{true: ", over a file", false: ", first"}[existed], func(t *testing.T) {
				t.Parallel()
				path := filepath.Join(t.TempDir(), "words.yaml")
				if existed {
					testutil.FailErr(t, "write", write(path, "first: a\n"))
				}
				file := openWords(t, path)
				testutil.FailErr(t, "write by hand", write(path, "hand: b\n"))
				if got := words(file); !maps.Equal(got, map[string]string{"hand": "b"}) {
					t.Fatalf("after the edit the settings are %v", got)
				}
				testutil.FailErr(t, "remove by hand", os.Remove(path))
				if existed {
					testutil.FailErr(t, "write", write(path, "first: a\n"))
				}
				once := false
				testutil.FailErr(t, "save", file.Update(addWord("ours", "c", func() {
					if !once {
						once = true
						testutil.FailErr(t, "write meanwhile", write(path, "later: d\n"))
					}
				})))
				want := map[string]string{"ours": "c", "later": "d"}
				if got, again := words(file), words(openWords(t, path)); !maps.Equal(got, want) || !maps.Equal(again, want) {
					t.Fatalf("after the save the settings are %v, and %v when opened again, want %v", got, again, want)
				}
			})
		}
	}
}

// A file that the host cannot read keeps its last settings in force and is never
// saved over, whatever keeps the host from reading it.
func TestAnUnreadableDeviceFileIsNotReplaced(t *testing.T) {
	t.Parallel()
	for name, spoil := range map[string]func(path string) error{
		"not the format": func(path string) error { return os.WriteFile(path, []byte("words: [\n"), 0o600) },
		"a folder": func(path string) error {
			return errors.Join(os.Remove(path), os.Mkdir(path, 0o700))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "words.yaml")
			testutil.FailErr(t, "write", os.WriteFile(path, []byte("first: a\n"), 0o600))
			file := openWords(t, path)
			testutil.FailErr(t, "spoil", spoil(path))
			before, _ := os.ReadFile(path)
			err := file.Update(addWord("ours", "c", func() {}))
			if refused, ok := errors.AsType[*settingsoverlay.DeviceFileRepairError](err); !ok || refused.Path != path || refused.Reason() == "" {
				t.Fatalf("save = %v", err)
			}
			if after, _ := os.ReadFile(path); string(after) != string(before) {
				t.Fatalf("the save changed the file to %q", after)
			}
			if got := words(file); !maps.Equal(got, map[string]string{"first": "a"}) {
				t.Fatalf("settings in force = %v", got)
			}
			if _, err := settingsoverlay.OpenDeviceFile(path, decodeWords); err == nil {
				t.Fatal("opening the file succeeded")
			}
			testutil.FailErr(t, "put the file right", errors.Join(os.RemoveAll(path), os.WriteFile(path, []byte("hand: b\n"), 0o600)))
			testutil.FailErr(t, "save again", file.Update(addWord("ours", "c", func() {})))
			if got := words(file); !maps.Equal(got, map[string]string{"hand": "b", "ours": "c"}) {
				t.Fatalf("after the repair the settings are %v", got)
			}
		})
	}
}

// A file that states nothing is no broken file: its settings are the defaults
// and a save goes through.
func TestADeviceFileWithoutSettingsTakesASave(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{"empty": "", "blank": "\n\n", "comments": "# nothing yet\n"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "words.yaml")
			testutil.FailErr(t, "write", os.WriteFile(path, []byte(text), 0o600))
			strict := func(data []byte) (words map[string]string, err error) {
				return words, yaml.NewDecoder(bytes.NewReader(data)).Decode(&words)
			}
			file, err := settingsoverlay.OpenDeviceFile(path, strict)
			testutil.FailErr(t, "open", err)
			if got := file.Load(); got != nil {
				t.Fatalf("settings = %v", *got)
			}
			testutil.FailErr(t, "save", file.Update(addWord("ours", "c", func() {})))
			if got := words(file); !maps.Equal(got, map[string]string{"ours": "c"}) {
				t.Fatalf("after the save the settings are %v", got)
			}
		})
	}
}
