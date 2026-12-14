package vocabsets

import (
    "maps"
    "reflect"
    "slices"
    "strings"

    "github.com/lycaon/lycaon/internal/pkgmanifest"
    "github.com/lycaon/lycaon/test/contract/invariants"
    "github.com/odvcencio/gotreesitter"
)

// Payload fields are required even when their values are nullable. Compare
// both the Python producer and its closed-key admission to the tagged Go
// wire type and the decoder's key inventory.
func verifyPayloadRecords(r *invariants.Run, decoder []string) {
    wire:=reflect.TypeFor[pkgmanifest.PayloadEntry]()
    fields:=map[string]string{}
    for f:=range wire.Fields() {
        t:=f.Type
        nullable:=t.Kind()==reflect.Pointer
        if nullable {t=t.Elem()}
        name:=f.Tag.Get("json")
        kind:=""
        switch t.Kind() {
        case reflect.Uint32,reflect.Int64: kind="int"
        case reflect.String: kind="str"
        default: r.Report("unsupported payload type %v for %s",t,name)
        }
        if nullable {kind+="|None"}
        fields[name]=kind
    }
    want:=slices.Sorted(maps.Keys(fields))
    if !slices.Equal(decoder,want){r.Diff("payload decoder against tagged fields",want,decoder)}

    const file="scripts/linux_release/payload_inventory.py"
    src:=r.Bytes(file)
    tree,lang,err:=invariants.ParseTreeSitter("python",src)
    if err!=nil {r.Fatalf("parse %s: %v",file,err)}
    defer tree.Release()
    s:=pySource{lang,src}
    var imports,classes,bindings,uses,constructors int
    var walk func(*gotreesitter.Node)
    walk=func(n *gotreesitter.Node) {
        switch s.kind(n) {
        case "import_from_statement":
            if s.text(s.field(n,"module_name"))=="typing" && s.text(s.field(n,"name"))=="TypedDict" && s.kind(n.Parent())=="module" { imports++ }
        case "class_definition":
            if s.text(s.field(n,"name"))=="PayloadEntry" && s.kind(n.Parent())=="module" && s.text(s.field(n,"superclasses"))=="(TypedDict)" {
                classes++
                body:=s.field(n,"body")
                got:=map[string]string{}
                for i:=0;i<body.NamedChildCount();i++ {
                    stmt:=body.NamedChild(i)
                    if s.kind(stmt)=="comment"{continue}
                    field:=stmt.NamedChild(0)
                    name:=s.text(s.field(field,"left"))
                    if name=="" || got[name]!="" || s.field(field,"right")!=nil {r.Report("payload field must be one required annotation at %s:%d",file,stmt.StartPoint().Row+1);continue}
                    got[name]=strings.Join(strings.Fields(s.text(s.field(field,"type"))),"")
                }
                if !maps.Equal(fields,got){r.Report("payload Python types %v differ from tagged fields %v",got,fields)}
            }
        case "assignment":
            if s.text(s.field(n,"left"))=="PAYLOAD_KEYS" && s.text(s.field(n,"right"))=="PayloadEntry.__required_keys__" && s.kind(n.Parent().Parent())=="module" {bindings++}
        case "comparison_operator":
            if strings.Join(strings.Fields(s.text(n)),"")=="set(row)!=PAYLOAD_KEYS" {uses++}
        case "call":
            if s.text(s.field(n,"function"))=="PayloadEntry" {
                constructors++
                args:=s.field(n,"arguments")
                var keys []string
                for i:=0;i<args.NamedChildCount();i++ {
                    arg:=args.NamedChild(i)
                    if s.kind(arg)!="comment"{keys=append(keys,s.text(s.field(arg,"name")))}
                }
                slices.Sort(keys)
                if !slices.Equal(keys,want){r.Diff("payload producer fields",want,keys)}
            }
        }
        for i:=0;i<n.NamedChildCount();i++ {walk(n.NamedChild(i))}
    }
    walk(tree.RootNode())
    if imports!=1||classes!=1||bindings!=1||uses!=1||constructors==0 {
        r.Report("require a direct TypedDict payload declaration and closed validation at %s: imports=%d types=%d required bindings=%d checks=%d constructors=%d",file,imports,classes,bindings,uses,constructors)
    }
}
