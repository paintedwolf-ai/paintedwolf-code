package vocabsets

import "github.com/odvcencio/gotreesitter"

// A direct JSON serialization consumes a concrete value. The shape of a
// method, route and dictionary alone does not distinguish a request from a
// route validator. A nested mapping can itself describe a dispatch table.
func pyRecordUse(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	args := n.Parent()
	if args == nil || args.Type(lang) != "argument_list" || args.NamedChildCount() == 0 || args.NamedChild(0).StartByte() != n.StartByte() {
		return ""
	}
	call := args.Parent()
	if call == nil || call.Type(lang) != "call" {
		return ""
	}
	fn := call.ChildByFieldName("function", lang)
	if fn != nil && (fn.Text(src) == "json.dumps" || fn.Text(src) == "json.dump") {
		return "serialized record"
	}
	return ""
}
