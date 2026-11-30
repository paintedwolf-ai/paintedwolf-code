package sshproxy

import (
	"net"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
)

var (
	defaultUserKnownHostsRel = []string{".ssh/known_hosts", ".ssh/known_hosts2"}
	defaultSystemKnownHosts  = []string{"/etc/ssh/ssh_known_hosts", "/etc/ssh/ssh_known_hosts2"}
	defaultSSHProbeFileNames = []string{"config", "id_rsa", "id_ed25519", "id_ecdsa", "id_dsa", "id_xmss", "id_ed25519_sk", "id_ecdsa_sk", "identity"}
)

// DirectSSHInvocation holds parsed OpenSSH client options and target endpoint from argv and env.
type DirectSSHInvocation struct {
	Host                  string
	Port                  uint16
	Destination           string
	StrictHostKeyChecking string
	UserKnownHostsFiles   []string
	GlobalKnownHostsFiles []string
	ExplicitIdentityFiles []string
	ExplicitConfigFile    string
	IdentityAgent         string
	HasProxyCommand       bool
	DefaultProbePaths     []string
}

const (
	sshShortFlagsNoArg   = "46AaCfGgKkMNnqsTtVvXxYy"
	sshShortFlagsWithArg = "BbcDEeFIiJLlmOopQRSWw"
)

// ParseDirectSSHInvocation extracts target host, port, known_hosts files, explicit identity files
// and agent configuration from an OpenSSH client argv and environment.
func ParseDirectSSHInvocation(argv []string, env []string, homeDir string) DirectSSHInvocation {
	inv := DirectSSHInvocation{
		Port:                  22,
		StrictHostKeyChecking: "ask",
		GlobalKnownHostsFiles: append([]string(nil), defaultSystemKnownHosts...),
	}
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok && k == "SSH_AUTH_SOCK" && strings.TrimSpace(v) != "" {
			inv.IdentityAgent = strings.TrimSpace(v)
		}
	}
	var userKnownHosts []string
	applyOption := func(opt string) {
		k, v, ok := splitSSHOption(opt)
		if !ok {
			return
		}
		switch strings.ToLower(k) {
		case "stricthostkeychecking":
			inv.StrictHostKeyChecking = strings.ToLower(strings.Trim(v, `"'`))
		case "userknownhostsfile":
			for _, token := range splitSSHPathList(v) {
				if strings.EqualFold(token, "none") {
					userKnownHosts = []string{}
					continue
				}
				userKnownHosts = append(userKnownHosts, canonicalOrClean(expandHomePath(token, homeDir)))
			}
		case "globalknownhostsfile":
			inv.GlobalKnownHostsFiles = nil
			for _, token := range splitSSHPathList(v) {
				if !strings.EqualFold(token, "none") {
					inv.GlobalKnownHostsFiles = append(inv.GlobalKnownHostsFiles, canonicalOrClean(expandHomePath(token, homeDir)))
				}
			}
		case "identityfile":
			p := expandHomePath(strings.Trim(v, `"'`), homeDir)
			if p != "" {
				inv.ExplicitIdentityFiles = append(inv.ExplicitIdentityFiles, canonicalOrClean(p))
			}
		case "identityagent":
			val := strings.Trim(v, `"'`)
			if strings.EqualFold(val, "none") {
				inv.IdentityAgent = ""
			} else if val != "" && !strings.EqualFold(val, "SSH_AUTH_SOCK") {
				inv.IdentityAgent = expandHomePath(val, homeDir)
			}
		case "port":
			if p, err := strconv.ParseUint(strings.Trim(v, `"'`), 10, 16); err == nil && p > 0 {
				inv.Port = uint16(p)
			}
		case "proxycommand", "proxyjump":
			if !strings.EqualFold(strings.Trim(v, `"'`), "none") {
				inv.HasProxyCommand = true
			}
		}
	}

	var positionals []string
	endFlags := false
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		if endFlags {
			positionals = append(positionals, arg)
			continue
		}
		if arg == "--" {
			endFlags = true
			continue
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positionals = append(positionals, arg)
			endFlags = true
			continue
		}
		flags := arg[1:]
		for j := 0; j < len(flags); j++ {
			ch := flags[j]
			if strings.IndexByte(sshShortFlagsNoArg, ch) >= 0 {
				continue
			}
			if strings.IndexByte(sshShortFlagsWithArg, ch) >= 0 {
				var val string
				if j+1 < len(flags) {
					val = flags[j+1:]
				} else if i+1 < len(argv) {
					i++
					val = argv[i]
				}
				switch ch {
				case 'p':
					if p, err := strconv.ParseUint(val, 10, 16); err == nil && p > 0 {
						inv.Port = uint16(p)
					}
				case 'i':
					if p := expandHomePath(val, homeDir); p != "" {
						inv.ExplicitIdentityFiles = append(inv.ExplicitIdentityFiles, canonicalOrClean(p))
					}
				case 'F':
					if !strings.EqualFold(val, "none") && val != "/dev/null" {
						inv.ExplicitConfigFile = canonicalOrClean(expandHomePath(val, homeDir))
					}
				case 'J':
					inv.HasProxyCommand = true
				case 'o':
					applyOption(val)
				}
				break
			}
			break
		}
	}
	if userKnownHosts != nil {
		inv.UserKnownHostsFiles = userKnownHosts
	} else if homeDir != "" {
		for _, rel := range defaultUserKnownHostsRel {
			inv.UserKnownHostsFiles = append(inv.UserKnownHostsFiles, canonicalOrClean(filepath.Join(homeDir, rel)))
		}
	}
	if homeDir != "" {
		for _, name := range defaultSSHProbeFileNames {
			inv.DefaultProbePaths = append(inv.DefaultProbePaths, canonicalOrClean(filepath.Join(homeDir, ".ssh", name)))
		}
	}
	if len(positionals) > 0 {
		target := positionals[0]
		if strings.HasPrefix(strings.ToLower(target), "ssh://") {
			if host, port := parseSSHURLTarget(target); host != "" {
				inv.Host = host
				if port > 0 {
					inv.Port = port
				}
			}
		} else {
			if at := strings.LastIndexByte(target, '@'); at >= 0 {
				target = target[at+1:]
			}
			inv.Host = strings.ToLower(strings.Trim(target, "[]"))
		}
	}
	if inv.Host != "" {
		inv.Destination = net.JoinHostPort(inv.Host, strconv.Itoa(int(inv.Port)))
	}
	return inv
}

// IsSSHTrustPath reports whether path names an SSH known_hosts trust file.
func IsSSHTrustPath(path string, explicitKnownHosts []string) bool {
	cand := canonicalOrClean(path)
	if cand == "" {
		return false
	}
	for _, exp := range explicitKnownHosts {
		if canonicalOrClean(exp) == cand {
			return true
		}
	}
	base := strings.ToLower(filepath.Base(cand))
	return strings.HasPrefix(base, "known_hosts") || strings.HasPrefix(base, "ssh_known_hosts")
}

// IsSSHClientReadProbe reports whether path lies inside ~/.ssh or /etc/ssh.
func IsSSHClientReadProbe(path string) bool {
	cand := canonicalOrClean(path)
	if cand == "" {
		return false
	}
	slashed := filepath.ToSlash(cand)
	return strings.Contains(slashed, "/.ssh/") || strings.HasSuffix(slashed, "/.ssh") || strings.HasPrefix(slashed, "/etc/ssh/")
}

func cutWhitespace(s string) (head, rest string, ok bool) {
	i := strings.IndexAny(s, " \t")
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+1:], true
}

func splitSSHOption(opt string) (key, val string, ok bool) {
	opt = strings.TrimSpace(opt)
	if opt == "" {
		return "", "", false
	}
	if eq := strings.IndexByte(opt, '='); eq > 0 {
		return strings.TrimSpace(opt[:eq]), strings.TrimSpace(opt[eq+1:]), true
	}
	return cutWhitespace(opt)
}

func splitSSHPathList(raw string) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if ch == '"' {
			inQuote = !inQuote
			continue
		}
		if (ch == ' ' || ch == '\t') && !inQuote {
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteByte(ch)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func expandHomePath(p, homeDir string) string {
	p = strings.TrimSpace(p)
	if p == "~" && homeDir != "" {
		return homeDir
	}
	if strings.HasPrefix(p, "~/") && homeDir != "" {
		return filepath.Join(homeDir, p[2:])
	}
	return p
}

func canonicalOrClean(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if c := fspath.CanonicalPath(p); c != "" {
		return c
	}
	return filepath.Clean(p)
}

func parseSSHURLTarget(raw string) (string, uint16) {
	trimmed := raw[len("ssh://"):]
	if slash := strings.IndexByte(trimmed, '/'); slash >= 0 {
		trimmed = trimmed[:slash]
	}
	if at := strings.LastIndexByte(trimmed, '@'); at >= 0 {
		trimmed = trimmed[at+1:]
	}
	if host, portStr, err := net.SplitHostPort(trimmed); err == nil {
		if p, pErr := strconv.ParseUint(portStr, 10, 16); pErr == nil && p > 0 {
			return strings.ToLower(strings.Trim(host, "[]")), uint16(p)
		}
	}
	return strings.ToLower(strings.Trim(trimmed, "[]")), 0
}
