//go:build !linux

package gitcredential

// servesUnconfigured: macOS keeps Git credentials in the Keychain, which a
// person selects with the osxkeychain helper; other platforms have no vault
// custody for Git credentials.
const servesUnconfigured = false
