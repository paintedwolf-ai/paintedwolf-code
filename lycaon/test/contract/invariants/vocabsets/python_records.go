package vocabsets

import (
	"strings"

	"github.com/odvcencio/gotreesitter"
)

// Look through a record's fields to its consuming expression. A dictionary
// used as a lookup, a key iterable, a validator or an unknown argument stays
// selected. A call that transports a literal HTTP method, route and body
// takes a request instance, independently of its wrapper's spelling.
func pyRecordUse(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	for p := n.Parent(); p != nil; p = n.Parent() {
		switch p.Type(lang) {
		case "argument_list":
			call := p.Parent()
			if call == nil || call.Type(lang) != "call" {
				return ""
			}
			fn := call.ChildByFieldName("function", lang)
			if fn == nil {
				return ""
			}
			for i := 0; i < p.NamedChildCount(); i++ {
				if p.NamedChild(i).StartByte() == n.StartByte() {
					if i == 0 && (fn.Text(src) == "json.dumps" || fn.Text(src) == "json.dump") {
						return "serialized record"
					}
					break
				}
				method, ok := pyStringLiteral(p.NamedChild(i), lang, src)
				if !ok || i+2 >= p.NamedChildCount() || p.NamedChild(i+2).StartByte() != n.StartByte() {
					continue
				}
				switch method {
				case "POST", "PUT", "PATCH", "DELETE", "GET":
					if route := p.NamedChild(i + 1); route.Type(lang) == "string" && strings.Contains(route.Text(src), "/") {
						return "HTTP payload"
					}
				}
			}
			return ""
		case "pair":
			if key := p.ChildByFieldName("key", lang); key == nil || key.Type(lang) != "string" {
				return ""
			}
			p = p.Parent()
			if p == nil || p.Type(lang) != "dictionary" {
				return ""
			}
		case "list", "tuple", "parenthesized_expression":
		default:
			return ""
		}
		n = p
	}
	return ""
}
