package repomap

import (
	"bytes"
	"context"

	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// HasEmbeddedSource reports whether a raw embedded region requires a
// child parse. Consumers matching callbacks to host spans must use the
// same admission rule, including for non-ASCII whitespace.
func HasEmbeddedSource(src []byte) bool { return len(bytes.TrimSpace(src)) != 0 }

func analyzeEmbeddedElement(ctx context.Context, hostLang *gotreesitter.Language, elem *gotreesitter.Node, src []byte, elemKind string, remaining *int, region RegionVisitor) embeddedAnalysis {
	var rawNode *gotreesitter.Node
	embLangName := "javascript"
	if elemKind == "style_element" {
		embLangName = "css"
	}
	for i := 0; i < int(elem.NamedChildCount()); i++ {
		child := elem.NamedChild(i)
		ct := child.Type(hostLang)
		if ct == "start_tag" && elemKind == "script_element" {
			var attrs ScriptAttributes
			for k := 0; k < int(child.NamedChildCount()); k++ {
				attr := child.NamedChild(k)
				switch attr.Type(hostLang) {
				case "attribute", "directive_attribute":
					attrs.Add(attr.Text(src))
				}
			}
			embLangName = attrs.Language()
		}
		if ct == "raw_text" {
			rawNode = child
		}
	}
	if rawNode == nil {
		return embeddedAnalysis{}
	}
	baseStartByte := int(rawNode.StartByte())
	baseEndByte := int(rawNode.EndByte())
	if baseEndByte <= baseStartByte || baseEndByte > len(src) {
		return embeddedAnalysis{}
	}
	embSrc := src[baseStartByte:baseEndByte]
	if !HasEmbeddedSource(embSrc) {
		return embeddedAnalysis{}
	}
	if embLangName == "" {
		return unavailableRegion(hostLang.Name, len(embSrc))
	}
	entry := grammars.DetectLanguageByName(embLangName)
	if *remaining == 0 {
		return embeddedAnalysis{failure: &tsparse.Failure{Reason: string(gotreesitter.ParseStopIterationLimit), Language: hostLang.Name, SourceBytes: len(src), Detail: "embedded analysis limit", ResourceLimit: maxEmbeddedElements, ResourceUnit: "embedded regions"}}
	}
	*remaining--
	if entry == nil || entry.Language() == nil {
		return unavailableRegion(embLangName, len(embSrc))
	}
	baseRow := int(rawNode.StartPoint().Row)
	baseCol := int(rawNode.StartPoint().Column)

	var child TreeFacts
	err := borrowRegion(ctx, *entry, embSrc, func(tree *gotreesitter.Tree, f TreeFacts) error {
		child = f
		if region != nil && f.HasTagger {
			return region(baseStartByte, baseEndByte, entry.Name, tree, f.clone())
		}
		return nil
	})
	if err != nil {
		return embeddedAnalysis{failure: parseFailure(err, entry.Name, len(embSrc))}
	}
	if !child.HasTagger {
		return unavailableRegion(embLangName, len(embSrc))
	}

	var out embeddedAnalysis
	for _, u := range child.Units {
		mapped := u
		mapped.FirstLine += baseRow
		mapped.LastLine += baseRow
		if mapped.NameLine > 0 {
			mapped.NameLine += baseRow
		}
		mapped.StartByte += baseStartByte
		mapped.EndByte += baseStartByte
		out.units = append(out.units, mapped)
	}
	for _, c := range child.Calls {
		mapped := c
		mapped.Line += baseRow
		if mapped.StartRow == 0 {
			mapped.StartCol += baseCol
		}
		if mapped.EndRow == 0 {
			mapped.EndCol += baseCol
		}
		mapped.StartRow += baseRow
		mapped.EndRow += baseRow
		mapped.StartByte += baseStartByte
		mapped.EndByte += baseStartByte
		out.calls = append(out.calls, mapped)
	}
	for _, f := range child.Callables {
		mapped := f
		mapped.FirstLine += baseRow
		mapped.LastLine += baseRow
		if mapped.NameLine > 0 {
			mapped.NameLine += baseRow
		}
		mapped.StartByte += baseStartByte
		mapped.EndByte += baseStartByte
		out.callables = append(out.callables, mapped)
	}
	return out
}

func unavailableRegion(lang string, size int) embeddedAnalysis {
	return embeddedAnalysis{failure: &tsparse.Failure{Reason: "tagger_configuration", Language: lang, SourceBytes: size, Detail: "embedded language analysis unavailable"}}
}

// A sealed cohort holds its host slot and a stable source copy. Embedded
// parses are synchronous and non-recursive (CSS/JS/TS/TSX). Borrow its
// source slice directly: at most one live child per active host and no
// independent reservation that could starve every host at saturation.
func borrowRegion(ctx context.Context, entry grammars.LangEntry, src []byte, visit func(*gotreesitter.Tree, TreeFacts) error) error {
	owner, _ := ctx.Value(activeHostKey{}).(*analysisScope)
	if owner == nil {
		return BorrowFacts(ctx, entry, src, NavigationFacts, visit)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	child, cancel := context.WithCancel(owner.parent)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	return borrowDirect(child, entry, src, NavigationFacts, nil, visit, owner)
}
