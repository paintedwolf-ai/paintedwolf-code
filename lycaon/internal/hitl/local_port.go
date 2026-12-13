package hitl

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// LocalPort is the canonical local-network port subject and grant predicate.
// Exactly one of AnyPort (with Port == 0) or Port in 1..65535 (with !AnyPort)
// must hold, along with at least one direction (Listen or Connect).
type LocalPort struct {
	Port    int  `json:"port,omitempty" yaml:"port,omitempty"`
	AnyPort bool `json:"any_port,omitempty" yaml:"any_port,omitempty"`
	Listen  bool `json:"listen,omitempty" yaml:"listen,omitempty"`
	Connect bool `json:"connect,omitempty" yaml:"connect,omitempty"`
}

// Valid reports whether the port selector is unambiguous and at least one direction is set.
func (p LocalPort) Valid() bool {
	if !p.Listen && !p.Connect {
		return false
	}
	if p.AnyPort {
		return p.Port == 0
	}
	return p.Port >= 1 && p.Port <= 65535
}

// Number returns the single port this selector names, or false for any
// port or an out-of-range value.
func (p LocalPort) Number() (uint16, bool) {
	if p.AnyPort || p.Port < 1 || p.Port > 65535 {
		return 0, false
	}
	return uint16(p.Port), true
}

// Clone returns a heap copy of the pointer, or nil when p is nil.
func (p *LocalPort) Clone() *LocalPort {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

// DirectionLabel describes the requested or granted directions in plain words.
func (p LocalPort) DirectionLabel() string {
	switch {
	case p.Listen && p.Connect:
		return "listen and connect"
	case p.Listen:
		return "listen"
	case p.Connect:
		return "connect"
	default:
		return ""
	}
}

// Pattern is the canonical, searchable grant pattern for this port and directions.
func (p LocalPort) Pattern() string {
	portStr := "any"
	if !p.AnyPort {
		portStr = strconv.Itoa(p.Port)
	}
	dirs := p.DirectionLabel()
	if dirs == "" {
		return portStr
	}
	return fmt.Sprintf("%s (%s)", portStr, dirs)
}

// TargetLabel is the card target label naming the port and its directions once.
func (p LocalPort) TargetLabel() string {
	dirs := p.DirectionLabel()
	if p.AnyPort {
		return "Any local port · " + dirs
	}
	return fmt.Sprintf("Port %d · %s", p.Port, dirs)
}

// Coverage is the grant's plain-language coverage phrase.
func (p LocalPort) Coverage() string {
	verb := ""
	switch {
	case p.Listen && p.Connect:
		verb = "listening on and connecting to"
	case p.Listen:
		verb = "listening on"
	case p.Connect:
		verb = "connecting to"
	}
	if p.AnyPort {
		return verb + " any local port"
	}
	return fmt.Sprintf("%s local port %d", verb, p.Port)
}

// TargetDetails returns the structured wire details for one local_port approval target.
func (p LocalPort) TargetDetails() map[string]any {
	details := map[string]any{
		"listen":  p.Listen,
		"connect": p.Connect,
	}
	if p.AnyPort {
		details["any_port"] = true
	} else {
		details["port"] = p.Port
	}
	return details
}

// LocalPortsFromDirections merges listen and connect port requests into a sorted,
// deduplicated list where each port appears once with its requested directions.
func LocalPortsFromDirections(listenRequested bool, listenPorts []uint16, connectRequested bool, connectPorts []uint16) []LocalPort {
	byPort := map[int]*LocalPort{}
	add := func(port int, anyPort, listen, connect bool) {
		key := port
		if anyPort {
			key = 0
		}
		entry := byPort[key]
		if entry == nil {
			entry = &LocalPort{Port: port, AnyPort: anyPort}
			byPort[key] = entry
		}
		if listen {
			entry.Listen = true
		}
		if connect {
			entry.Connect = true
		}
	}
	if listenRequested {
		if len(listenPorts) == 0 {
			add(0, true, true, false)
		} else {
			for _, p := range listenPorts {
				add(int(p), false, true, false)
			}
		}
	}
	if connectRequested {
		if len(connectPorts) == 0 {
			add(0, true, false, true)
		} else {
			for _, p := range connectPorts {
				add(int(p), false, false, true)
			}
		}
	}
	out := make([]LocalPort, 0, len(byPort))
	for _, entry := range byPort {
		out = append(out, *entry)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].AnyPort != out[j].AnyPort {
			return out[i].AnyPort
		}
		return out[i].Port < out[j].Port
	})
	return out
}

// LocalPortsCoverage summarizes one or more LocalPort subjects in one phrase.
func LocalPortsCoverage(ports []LocalPort) string {
	if len(ports) == 1 {
		return ports[0].Coverage()
	}
	parts := make([]string, 0, len(ports))
	for _, lp := range ports {
		parts = append(parts, lp.Coverage())
	}
	return strings.Join(parts, "; ")
}
