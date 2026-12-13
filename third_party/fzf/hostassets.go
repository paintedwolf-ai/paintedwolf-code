package fzfassets

import (
	_ "embed"
	"strings"
)

//go:embed shell/key-bindings.bash
var bashKeyBindings []byte

//go:embed shell/completion.bash
var bashCompletion []byte

//go:embed shell/key-bindings.zsh
var zshKeyBindings []byte

//go:embed shell/completion.zsh
var zshCompletion []byte

//go:embed shell/key-bindings.fish
var fishKeyBindings []byte

//go:embed shell/completion.fish
var fishCompletion []byte

//go:embed shell/key-bindings.nu
var nushellKeyBindings []byte

//go:embed shell/completion.nu
var nushellCompletion []byte

//go:embed man/man1/fzf.1
var manPage []byte

func formatScript(label string, content []byte) string {
	return "### " + label + " ###\n" + strings.TrimSpace(string(content)) + "\n### end: " + label + " ###\n"
}

// BashScript returns the exact upstream fzf --bash shell integration output.
func BashScript() string {
	return formatScript("key-bindings.bash", bashKeyBindings) + formatScript("completion.bash", bashCompletion)
}

// ZshScript returns the exact upstream fzf --zsh shell integration output.
func ZshScript() string {
	return formatScript("key-bindings.zsh", zshKeyBindings) + formatScript("completion.zsh", zshCompletion)
}

// FishScript returns the exact upstream fzf --fish shell integration output.
func FishScript() string {
	return formatScript("key-bindings.fish", fishKeyBindings) + formatScript("completion.fish", fishCompletion)
}

// NushellScript returns the exact upstream fzf --nushell shell integration output.
func NushellScript() string {
	return formatScript("key-bindings.nu", nushellKeyBindings) + formatScript("completion.nu", nushellCompletion)
}

// ManPage returns the exact pinned upstream fzf(1) manual source bytes.
func ManPage() []byte {
	return manPage
}
