package requestscope

import "regexp"

// InvalidClientID tells a caller what a client ID looks like.
const InvalidClientID = "client_id must be 1 to 256 letters, digits, colons, periods, underscores or hyphens"

var clientID = regexp.MustCompile(`^[a-zA-Z0-9:._-]{1,256}$`)

// ValidClientID reports whether id has the published format of a window's ID.
func ValidClientID(id string) bool { return clientID.MatchString(id) }
