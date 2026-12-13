//go:build !darwin && !windows

package httpclient

// environmentTrustKeys are the variables crypto/x509 reads on this platform
// to replace the system trust store.
var environmentTrustKeys = []string{"SSL_CERT_FILE", "SSL_CERT_DIR"}
