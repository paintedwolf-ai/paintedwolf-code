package logscli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/argv"
	"github.com/lycaon/lycaon/internal/configdir"
	execpkg "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/logview"
)

func configUsage(prog string) string {
	return fmt.Sprintf(`usage: %s config [get KEY | set KEY VALUE | path | edit]

With no arguments, prints all settings. Config lives at %s/logview.yaml.
edit opens it in $EDITOR: a program with optional arguments, such as "code --wait".`, prog, configdir.Label())
}

func runConfig(out io.Writer, prog string, f flags, cfg logview.Config) error {
	args := f.pos
	if len(args) == 0 {
		for _, k := range logview.ConfigKeys() {
			v, err := cfg.GetField(k)
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintf(out, "%-14s %s\n", k, v); err != nil {
				return err
			}
		}
		return nil
	}

	switch args[0] {
	case "path":
		p, err := logview.ConfigPath()
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, p)
		return err
	case "get":
		if len(args) < 2 {
			return fmt.Errorf("usage: %s config get KEY", prog)
		}
		v, err := cfg.GetField(args[1])
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, v)
		return err
	case "set":
		if len(args) < 3 {
			return fmt.Errorf("usage: %s config set KEY VALUE", prog)
		}
		if err := cfg.SetField(args[1], args[2]); err != nil {
			return err
		}
		if err := cfg.Save(); err != nil {
			return err
		}
		_, err := fmt.Fprintf(out, "set %s = %s\n", args[1], args[2])
		return err
	case "edit":
		return editConfig(cfg)
	default:
		return fmt.Errorf("unknown config command %q\n\n%s", args[0], configUsage(prog))
	}
}

func editConfig(cfg logview.Config) error {
	if err := cfg.Save(); err != nil {
		return err
	}
	path, err := logview.ConfigPath()
	if err != nil {
		return err
	}
	editor, args, err := editorCommand(os.Getenv("EDITOR"))
	if err != nil {
		return err
	}
	ctx := context.Background()
	cmd, cleanup, err := execpkg.PrepareCommand(ctx, editor, append(args, path), execpkg.ExecOpts{
		Launch: execpkg.HostLaunch("log_config_editor"),
	})
	if err != nil {
		return err
	}
	defer cleanup()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return execpkg.RunPrepared(ctx, cmd)
}

// editorCommand reads $EDITOR as a program with optional arguments. A value that
// names an executable as written is that program, so a path with spaces needs no
// quotes.
func editorCommand(value string) (string, []string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "vi", nil, nil
	}
	if _, err := execpkg.LookPath(value); err == nil {
		return value, nil, nil
	}
	env, name, args, err := argv.SplitCommandLine(value)
	if err != nil {
		return "", nil, fmt.Errorf("read EDITOR: %w", err)
	}
	if len(env) > 0 {
		return "", nil, fmt.Errorf("read EDITOR: %w", argv.ErrEnvAssignmentCommand)
	}
	return name, args, nil
}
