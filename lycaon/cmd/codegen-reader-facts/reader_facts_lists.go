package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// readerFactSkillPages are the skill references that list the reader vocabulary.
// They are not rendered with includes, so each holds the lists between markers.
var readerFactSkillPages = []string{
	"write-a-skill/references/FORMAT.md",
	"write-prompt-override/references/prompt-layering.md",
}

// syncReaderFactLists writes or checks the fact and family lists in each skill page.
func syncReaderFactLists(moduleRoot, skillsDir string, check bool) error {
	doc, err := loadReaderFactCatalog(moduleRoot)
	if err != nil {
		return err
	}
	facts, families := readerFactLists(doc)
	for _, page := range readerFactSkillPages {
		target := filepath.Join(skillsDir, filepath.FromSlash(page))
		text, err := os.ReadFile(target) // #nosec G304 -- fixed page under skillsDir
		if err != nil {
			return err
		}
		for _, list := range []struct{ name, body string }{{"reader-facts", facts}, {"reader-fact-families", families}} {
			if text, err = replaceGeneratedList(text, list.name, list.body); err != nil {
				return fmt.Errorf("%s: %w", target, err)
			}
		}
		if err := syncGeneratedFile(target, text, check); err != nil {
			return err
		}
	}
	return nil
}

// replaceGeneratedList puts body between the name's begin and end markers.
func replaceGeneratedList(text []byte, name, body string) ([]byte, error) {
	begin, end := "<!-- generated:"+name+" -->", "<!-- /generated:"+name+" -->"
	if bytes.Count(text, []byte(begin)) != 1 || bytes.Count(text, []byte(end)) != 1 {
		return nil, fmt.Errorf("want one %s and one %s", begin, end)
	}
	head, rest, _ := bytes.Cut(text, []byte(begin))
	_, tail, found := bytes.Cut(rest, []byte(end))
	if !found {
		return nil, fmt.Errorf("%s stands before %s", end, begin)
	}
	return slices.Concat(head, []byte(begin+body+end), tail), nil
}

// readerFactLists writes the catalog's scalars and families as prose lists.
// Scalars that share a first word are grouped as `word_{a,b}`.
func readerFactLists(doc readerFactCatalogFile) (facts, families string) {
	groups := map[string][]string{}
	for _, f := range doc.Facts {
		word, rest, _ := strings.Cut(f.Name, "_")
		groups[word] = append(groups[word], rest)
	}
	var names []string
	for word, rests := range groups {
		slices.Sort(rests)
		switch {
		case len(rests) > 1 && rests[0] != "":
			names = append(names, "`"+word+"_{"+strings.Join(rests, ",")+"}`")
		default:
			for _, rest := range rests {
				names = append(names, "`"+strings.TrimSuffix(word+"_"+rest, "_")+"`")
			}
		}
	}
	slices.Sort(names)
	patterns := make([]string, 0, len(doc.Families))
	for _, fam := range doc.Families {
		patterns = append(patterns, "`"+strings.NewReplacer("{", "<", "}", ">").Replace(fam.Pattern)+"`")
	}
	return strings.Join(names, ", "), strings.Join(patterns, ", ")
}
