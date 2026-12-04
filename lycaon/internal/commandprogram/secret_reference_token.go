package commandprogram

import "regexp"

var secretReferenceTokenPattern = regexp.MustCompile(`\{\{paintedwolf-secret:([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\}\}`)

func containsSecretReferenceToken(text string) bool {
	return secretReferenceTokenPattern.MatchString(text)
}
