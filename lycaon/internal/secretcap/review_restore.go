package secretcap

import (
	"errors"
	"slices"
	"strings"
)

var errHiddenPart = errors.New("the edit changed the text around a " + executionRedaction + " that stands for a hidden part of a secret, so that part cannot be put back")

// RestoreReviewed turns the text a person approved, in which references and
// masks stand for values, back into file content. shown are the texts the
// review was made from, the proposed one last. What the review hid comes back
// at each place that the person left as it was.
func (r *Resolution) RestoreReviewed(approved string, shown ...string) (string, error) {
	if !r.Resolved() {
		return r.Substitute(approved)
	}
	set := r.echoes()
	restore := restoration{spellings: map[string][]string{}}
	// The proposed text answers before an earlier one.
	for _, text := range slices.Backward(shown) {
		review := newReview(text, set.hidden(text))
		if review.shown == approved {
			return text, nil
		}
		restore.reviews = append(restore.reviews, review)
	}
	restore.collectSpellings()

	lines := strings.SplitAfter(approved, "\n")
	total, seen := map[string]int{}, map[string]int{}
	for _, line := range lines {
		total[strings.TrimSuffix(line, "\n")]++
	}
	var out strings.Builder
	loose := false
	for _, line := range lines {
		text, ended := strings.CutSuffix(line, "\n")
		file, found, err := restore.line(text, seen[text], total[text])
		if err == nil && !found {
			var open bool
			file, open, err = restore.edited(r, text)
			loose = loose || open
		}
		if err != nil {
			return "", err
		}
		seen[text]++
		out.WriteString(file)
		if ended {
			out.WriteByte('\n')
		}
	}
	// Typed stars stay text only while every hidden part is where it was.
	if loose && restore.lost() {
		return "", errHiddenPart
	}
	return out.String(), nil
}

// restoration puts hidden text back into an approved one, line by line.
type restoration struct {
	reviews []review
	// spellings are, by reference, the texts it replaced in the reviews.
	spellings map[string][]string
}

// review is a text as a person sees it, by line.
type review struct {
	shown string
	lines []*reviewLine
}

// reviewLine is one shown line and what the file holds there.
type reviewLine struct {
	shown, file string
	spots       []spot
	// unclear reports a hidden place that runs into the text beside it.
	unclear, kept bool
}

// spot is a reference or mask of a line, with the text on its two sides.
type spot struct {
	token, left, right string
	// text is what the file holds there, and hidden that the screen put the token.
	text         string
	hidden, kept bool
}

func newReview(text string, places []hiddenPlace) review {
	var v review
	var shown, file strings.Builder
	hidden := map[int]string{}
	flush := func() {
		v.lines = append(v.lines, newReviewLine(shown.String(), file.String(), hidden))
		v.shown += shown.String()
		shown.Reset()
		file.Reset()
		hidden = map[int]string{}
	}
	pass := func(part string) {
		for {
			line, rest, ended := strings.Cut(part, "\n")
			shown.WriteString(line)
			file.WriteString(line)
			if !ended {
				return
			}
			flush()
			v.shown += "\n"
			part = rest
		}
	}
	at := 0
	for _, place := range places {
		pass(text[at:place.start])
		hidden[shown.Len()] = text[place.start:place.end]
		shown.WriteString(place.shown)
		file.WriteString(text[place.start:place.end])
		at = place.end
	}
	pass(text[at:])
	flush()
	return v
}

func newReviewLine(shown, file string, hidden map[int]string) *reviewLine {
	line := &reviewLine{shown: shown, file: file, spots: spotsOf(shown)}
	aligned := 0
	for i := range line.spots {
		s := &line.spots[i]
		if text, ok := hidden[len(s.left)]; ok {
			s.text, s.hidden = text, true
			aligned++
		}
	}
	line.unclear = aligned != len(hidden)
	return line
}

// spotsOf finds the references and masks of a shown line.
func spotsOf(line string) []spot {
	var spots []spot
	for at := 0; at < len(line); {
		size := 0
		if n, whole := referenceAt([]byte(line[at:min(len(line), at+len(referenceForm))])); whole {
			size = n
		} else if strings.HasPrefix(line[at:], executionRedaction) {
			size = len(executionRedaction)
		}
		if size == 0 {
			at++
			continue
		}
		token := line[at : at+size]
		spots = append(spots, spot{token: token, left: line[:at], right: line[at+size:], text: token})
		at += size
	}
	return spots
}

func (r *restoration) collectSpellings() {
	for _, review := range r.reviews {
		for _, line := range review.lines {
			for _, s := range line.spots {
				if s.hidden && !slices.Contains(r.spellings[s.token], s.text) {
					r.spellings[s.token] = append(r.spellings[s.token], s.text)
				}
			}
		}
	}
}

// line is the file's text for an approved line that a review showed. nth of
// total are its place among the approved lines that look the same. Lines that
// look the same and hide different text are told apart only while all remain.
func (r *restoration) line(shown string, nth, total int) (file string, found bool, err error) {
	for _, review := range r.reviews {
		var alike []string
		for _, line := range review.lines {
			if line.shown == shown {
				line.kept = true
				alike = append(alike, line.file)
			}
		}
		if found || len(alike) == 0 {
			continue
		}
		found = true
		switch {
		case len(distinct(alike)) == 1:
			file = alike[0]
		case total == len(alike):
			file = alike[nth]
		case strings.Contains(shown, executionRedaction):
			return "", true, errHiddenPart
		default:
			return "", true, errSeveralSpelling
		}
	}
	return file, found, nil
}

// edited is the file's text for a line that the person changed or added. loose
// reports a mask in it that no review explains.
func (r *restoration) edited(values *Resolution, line string) (file string, loose bool, err error) {
	var out strings.Builder
	at := 0
	for _, s := range spotsOf(line) {
		out.WriteString(line[at:len(s.left)])
		at = len(s.left) + len(s.token)
		texts := r.beside(s)
		switch {
		case len(texts) == 1:
			out.WriteString(texts[0])
		case s.token == executionRedaction && len(texts) > 1:
			return "", false, errHiddenPart
		case s.token == executionRedaction:
			loose = true
			out.WriteString(s.token)
		default:
			text, err := values.added(s.token, r.spellings[s.token])
			if err != nil {
				return "", false, err
			}
			out.WriteString(text)
		}
	}
	out.WriteString(line[at:])
	return out.String(), loose, nil
}

// beside lists what the latest review that has it holds at a place with the
// same text before it, or the same text after it.
func (r *restoration) beside(s spot) []string {
	for _, review := range r.reviews {
		var texts []string
		for _, line := range review.lines {
			for i := range line.spots {
				was := &line.spots[i]
				if was.token == s.token && (sameText(was.left, s.left) || sameText(was.right, s.right)) {
					was.kept = true
					texts = append(texts, was.text)
				}
			}
		}
		if len(texts) > 0 {
			return distinct(texts)
		}
	}
	return nil
}

// sameText reports equal texts that say something of their place.
func sameText(a, b string) bool { return a == b && strings.TrimSpace(a) != "" }

// lost reports a mask that hides something and stands nowhere anymore.
func (r *restoration) lost() bool {
	for _, review := range r.reviews {
		for _, line := range review.lines {
			if line.kept {
				continue
			}
			if line.unclear || slices.ContainsFunc(line.spots, func(s spot) bool { return s.hidden && !s.kept && s.token == executionRedaction }) {
				return true
			}
		}
	}
	return false
}

func distinct(texts []string) []string {
	texts = slices.Clone(texts)
	slices.Sort(texts)
	return slices.Compact(texts)
}

// added is the text for a reference that the person put into the review.
func (r *Resolution) added(reference string, spellings []string) (string, error) {
	switch len(spellings) {
	case 0:
		return r.Substitute(reference)
	case 1:
		return spellings[0], nil
	default:
		return "", errSeveralSpelling
	}
}
