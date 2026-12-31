//go:build linux

package launchguard

import (
	"debug/elf"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func buildMountTransitionImage(output string) error {
	command := exec.Command("python3", "-m", "scripts.linux_release.mount_intake", "--output", output, "--architecture", runtime.GOARCH)
	command.Dir = filepath.Join("..", "..", "..")
	if out, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("build actual fixed intake transition: %w\n%s", err, out)
	}
	return nil
}

func TestMountTransitionBuildIsFreestandingAndRefusesUnprivilegedInputs(t *testing.T) {
	image := fixtureBinary(t, "pw-mount-intake-transition")
	object, err := elf.Open(image)
	testutil.FailErr(t, "inspect fixed transition", err)
	defer func() { _ = object.Close() }()
	machine := map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64}[runtime.GOARCH]
	if object.Machine != machine || object.Type != elf.ET_EXEC {
		t.Fatalf("transition machine/type %s/%s", object.Machine, object.Type)
	}
	for _, program := range object.Progs {
		if program.Type == elf.PT_INTERP || program.Type == elf.PT_DYNAMIC || program.Type == elf.PT_TLS {
			t.Fatalf("transition uses runtime segment %s", program.Type)
		}
	}
	raw, err := os.ReadFile(image)
	testutil.FailErr(t, "read compiled transition", err)
	badMachine := append([]byte(nil), raw...)
	binary.LittleEndian.PutUint16(badMachine[18:], uint16(elf.EM_NONE))
	badTable := append([]byte(nil), raw...)
	binary.LittleEndian.PutUint64(badTable[40:], uint64(len(raw)-1))
	badEntry := append([]byte(nil), raw...)
	phoff := binary.LittleEndian.Uint64(raw[32:])
	phsize := uint64(binary.LittleEndian.Uint16(raw[54:]))
	phnum := uint64(binary.LittleEndian.Uint16(raw[56:]))
	for index := uint64(0); index < phnum; index++ {
		row := phoff + index*phsize
		if binary.LittleEndian.Uint32(raw[row:]) == uint32(elf.PT_LOAD) && binary.LittleEndian.Uint32(raw[row+4:])&uint32(elf.PF_X) != 0 {
			fileSize := binary.LittleEndian.Uint64(raw[row+32:])
			address := binary.LittleEndian.Uint64(raw[row+16:])
			binary.LittleEndian.PutUint64(badEntry[24:], address+fileSize)
			binary.LittleEndian.PutUint64(badEntry[row+40:], fileSize+1)
			break
		}
	}
	// The driver prints the refusal itself, so a driver that cannot run fails
	// the test instead of counting as a refusal.
	const driver = `
from pathlib import Path
import sys
from scripts.linux_release.mount_intake import inspect
try:
    inspect(Path(sys.argv[1]).read_bytes(), sys.argv[2])
except ValueError as refusal:
    print("refused:", refusal)
else:
    print("accepted")
`
	for _, tc := range []struct {
		name, want string
		content    []byte
	}{
		{"compiled transition", "accepted", raw},
		{"wrong machine", "refused: intake transition is not the selected native static ELF", badMachine},
		{"truncated section table", "refused: intake transition has invalid ELF metadata", badTable},
		{"entry in executable zero fill", "refused: intake transition has no bounded executable entry/stack", badEntry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "transition-elf")
			testutil.FailErr(t, "write transition", os.WriteFile(path, tc.content, 0o600))
			command := exec.Command("python3", "-c", driver, path, runtime.GOARCH)
			command.Dir = filepath.Join("..", "..", "..")
			out, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("run inspection: %v\n%s", err, out)
			}
			if got := strings.TrimSpace(string(out)); got != tc.want {
				t.Fatalf("inspection = %q, want %q", got, tc.want)
			}
		})
	}

	file, err := os.Open(image)
	testutil.FailErr(t, "retain fixed transition", err)
	defer func() { _ = file.Close() }()
	for name, environment := range map[string][]string{"empty": {}, "caller environment": {"UNTRUSTED_INPUT=1"}} {
		t.Run(name, func(t *testing.T) {
			command := exec.Command("/proc/self/fd/3")
			command.Env, command.ExtraFiles = environment, []*os.File{file}
			if os.Getuid() == 0 {
				command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 1000, Gid: 1000}}
			}
			out, err := command.CombinedOutput()
			if err == nil || command.ProcessState == nil || command.ProcessState.ExitCode() != 125 || len(out) != 0 {
				t.Fatalf("unprivileged transition: state=%v err=%v output=%q", command.ProcessState, err, out)
			}
		})
	}
}
