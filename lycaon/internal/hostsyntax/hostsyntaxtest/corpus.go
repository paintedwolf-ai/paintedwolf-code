// Package hostsyntaxtest holds the hostile value corpus every encoder's
// round-trip invariant feeds through its real consumer.
package hostsyntaxtest

// HostileNames holds every byte except NUL and "/" (which no file name or
// argument component can carry) between two letters, Unicode classes the
// encoders treat differently, and tokens each consumer gives meaning to.
func HostileNames() []string {
	names := []string{
		"wolf-🐺", "a\u2028b", "a\u2029b", "a\u00a0b", "a\u200bb", "\ufeffbom", "e\u0301", "\u202eright", "\U0001d11e",
		"\ue000pua", "a\u0085b", "a\ufffeb", "\xed\xa0\x80surrogate", "\xf4\x90\x80\x80over", "\xe2\x82trunc",
		"-leading", "--", "-n x", " leading", "trailing ", "~home", "#hash", "a=b", "$HOME", "${x}", "$(id)", "`id`",
		"'", "it's", "it's$x", "a&'b", "a{'b", "a#'b", "#a'b", `\`, `"q"`, "!bang", "a;b|c&d", "*?[a]", "%h%p%%%r%n%f%C%d%u", "%", "{LeftBrace}",
		"\x01lead", "trail\x01", "\x01\x02", "it's\nq",
	}
	for b := 1; b < 256; b++ {
		if b != '/' {
			names = append(names, "d"+string([]byte{byte(b)})+"x")
		}
	}
	return names
}
