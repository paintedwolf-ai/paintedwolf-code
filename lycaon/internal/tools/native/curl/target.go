package curl

import (
	"net/url"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
)

// setURL takes the URL operand as curl sends it, so that review, the address
// check and the request all see one path. remoteName is -O: the last part of
// that path names the output file.
func (o *options) setURL(operand commandprogram.Field, remoteName bool) error {
	o.url = operand.Value
	if !strings.Contains(o.url, "://") {
		o.url = "http://" + o.url
	}
	if !o.pathAsIs {
		o.url = withoutDotSegments(o.url)
	}
	if !remoteName {
		return nil
	}
	if o.output.path() != "" {
		return usage("-O", "either -o FILE or -O, not both")
	}
	base, _, _ := strings.Cut(o.url, "#")
	base, _, _ = strings.Cut(base, "?")
	_, rest, _ := strings.Cut(base, "://")
	_, path, _ := strings.Cut(rest, "/")
	operand.Value = path[strings.LastIndexByte(path, '/')+1:]
	if operand.Value == "" || operand.Value == "." || operand.Value == ".." {
		return usage("-O", "a URL that ends in a file name; otherwise name the file with -o FILE")
	}
	o.setFile(&o.output, operand, true)
	return nil
}

// withoutDotSegments resolves . and .. in the URL's path. A URL without them
// keeps its exact text.
func withoutDotSegments(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	resolved := u.ResolveReference(u)
	if resolved.EscapedPath() == u.EscapedPath() {
		return raw
	}
	return resolved.String()
}
