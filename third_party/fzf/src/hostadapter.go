package fzf

import (
	"errors"
	"slices"

	"github.com/junegunn/fzf/src/algo"
	"github.com/junegunn/fzf/src/util"
)

// HostOptions holds the parsed fzf options for one isolated host invocation.
// All fields are derived strictly from explicit arguments, invocation
// environment, and option-file bytes without consulting ambient process state.
type HostOptions struct {
	Options             *Options
	Scheme              string
	AlgoVersion         int
	HistoryPath         string
	HistoryMax          int
	HasWalkerFlag       bool
	HasListen           bool
	ListenAddr          string
	ListenUnsafe        bool
	HasPreview          bool
	PreviewCommand      string
	HasTmux             bool
	BindEffectActions   []string
	DefaultCommand      string
	DefaultOptsFilePath string
	Filter              *string
	Query               string
	Help                bool
	Version             bool
	Bash                bool
	Zsh                 bool
	Fish                bool
	Nushell             bool
	ReadZero            bool
	PrintZero           bool
	PrintQuery          bool
	Tac                 bool
	NoSort              bool
	Tail                int
	HeaderLines         int
	Ansi                bool
	// Words are the options of argv in order, and Defaults the ones the option
	// file and FZF_DEFAULT_OPTS put before them.
	Words, Defaults []HostOptionWord
}

// HostOptionError is a refused argv. Word is the index of the option it names,
// or -1 when the options are refused together. Unknown marks a word that is no
// option of fzf.
type HostOptionError struct {
	Word    int
	Unknown bool
	Err     error
}

func (e *HostOptionError) Error() string { return e.Err.Error() }

func (e *HostOptionError) Unwrap() error { return e.Err }

// ParseHostOptions parses fzf options using only the supplied argv, invocation
// env, option-file snapshot bytes, and stdinIsTTY fact. It never reads ambient
// os.Getenv, os.Stdin, or filesystem paths.
func ParseHostOptions(argv []string, env map[string]string, defaultOptsFile []byte, stdinIsTTY bool) (*HostOptions, error) {
	getenv := func(key string) string {
		if env == nil {
			return ""
		}
		return env[key]
	}

	opts := defaultOptionsWithEnv(getenv)
	index := 0
	state := &hostParseState{}

	// 1. Options from FZF_DEFAULT_OPTS_FILE snapshot (highest base layer).
	optsFilePath := getenv("FZF_DEFAULT_OPTS_FILE")
	if len(defaultOptsFile) > 0 {
		label := optsFilePath
		if label == "" {
			label = "$FZF_DEFAULT_OPTS_FILE"
		}
		words, parseErr := parseShellWords(string(defaultOptsFile))
		if parseErr != nil {
			return nil, errors.New(label + ": " + parseErr.Error())
		}
		if len(words) > 0 {
			if err := parseOptionsWithHost(&index, opts, words, state); err != nil {
				return nil, errors.New(label + ": " + err.Error())
			}
		}
	}

	// 2. Options from FZF_DEFAULT_OPTS string.
	if raw := getenv("FZF_DEFAULT_OPTS"); raw != "" {
		words, parseErr := parseShellWords(raw)
		if parseErr != nil {
			return nil, errors.New("$FZF_DEFAULT_OPTS: " + parseErr.Error())
		}
		if len(words) > 0 {
			if err := parseOptionsWithHost(&index, opts, words, state); err != nil {
				return nil, errors.New("$FZF_DEFAULT_OPTS: " + err.Error())
			}
		}
	}

	// 3. Explicit command-line arguments.
	defaults := state.words
	state.words, state.wordsDone = nil, false
	if err := parseOptionsWithHost(&index, opts, argv, state); err != nil {
		word := -1
		if !state.wordsDone && len(state.words) > 0 {
			word = state.words[len(state.words)-1].Index
		}
		return nil, &HostOptionError{Word: word, Unknown: state.unknown, Err: err}
	}

	// 4. Default scheme and criteria selection using explicit stdinIsTTY.
	if len(opts.Scheme) == 0 {
		opts.Scheme = "default"
		if len(opts.Criteria) == 0 {
			if !opts.hasReloadOrTransformOnStart() && stdinIsTTY {
				opts.Scheme = "path"
			}
			_, opts.Criteria, _ = parseScheme(opts.Scheme)
		}
	}

	// 5. Final option validation.
	if err := validateOptions(opts); err != nil {
		return nil, err
	}

	// 6. Pure non-global post-processing needed for matching parity.
	if !opts.Extended || len(opts.Nth) == 1 {
		for _, r := range opts.Nth {
			if r.begin == rangeEllipsis && r.end == rangeEllipsis {
				opts.Nth = make([]Range, 0)
				break
			}
		}
	}

	algoVersion := 2
	if state.algoV1 {
		algoVersion = 1
	}

	var listenAddr string
	if opts.ListenAddr != nil {
		if opts.ListenAddr.sock != "" {
			listenAddr = opts.ListenAddr.sock
		} else if opts.ListenAddr.host != "" {
			listenAddr = opts.ListenAddr.host
		}
	}

	historyMax := defaultHistoryMax
	if opts.History != nil && opts.History.maxSize > 0 {
		historyMax = opts.History.maxSize
	}

	return &HostOptions{
		Options:             opts,
		Scheme:              opts.Scheme,
		AlgoVersion:         algoVersion,
		HistoryPath:         state.historyPath,
		HistoryMax:          historyMax,
		HasWalkerFlag:       state.hasWalkerFlag,
		HasListen:           opts.ListenAddr != nil,
		ListenAddr:          listenAddr,
		ListenUnsafe:        opts.Unsafe,
		HasPreview:          len(opts.Preview.command) > 0,
		PreviewCommand:      opts.Preview.command,
		HasTmux:             opts.Tmux != nil,
		BindEffectActions:   collectBindEffectActions(opts),
		DefaultCommand:      getenv("FZF_DEFAULT_COMMAND"),
		DefaultOptsFilePath: optsFilePath,
		Filter:              opts.Filter,
		Query:               opts.Query,
		Help:                opts.Help,
		Version:             opts.Version,
		Bash:                opts.Bash,
		Zsh:                 opts.Zsh,
		Fish:                opts.Fish,
		Nushell:             opts.Nushell,
		ReadZero:            opts.ReadZero,
		PrintZero:           opts.PrintSep == "\x00",
		PrintQuery:          opts.PrintQuery,
		Tac:                 opts.Tac,
		NoSort:              opts.Sort == 0,
		Tail:                opts.Tail,
		HeaderLines:         opts.HeaderLines,
		Ansi:                opts.Ansi,
		Words:               state.words,
		Defaults:            defaults,
	}, nil
}

func collectBindEffectActions(opts *Options) []string {
	if opts == nil || len(opts.Keymap) == 0 {
		return nil
	}
	seen := map[string]struct{}{}
	for _, actions := range opts.Keymap {
		for _, act := range actions {
			if isEffectActionType(act.t) {
				seen[act.t.String()] = struct{}{}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func isEffectActionType(t actionType) bool {
	switch t {
	case actExecute, actExecuteSilent, actExecuteMulti, actBecome,
		actReload, actReloadSync, actPreview, actChangePreview,
		actTransform, actTransformBorderLabel, actTransformGhost,
		actTransformHeader, actTransformHeaderLines, actTransformFooter,
		actTransformHeaderLabel, actTransformFooterLabel, actTransformInputLabel,
		actTransformListLabel, actTransformNth, actTransformWithNth,
		actTransformPointer, actTransformPreviewLabel, actTransformPrompt,
		actTransformQuery, actTransformSearch,
		actBgTransform, actBgTransformBorderLabel, actBgTransformGhost,
		actBgTransformHeader, actBgTransformHeaderLines, actBgTransformFooter,
		actBgTransformHeaderLabel, actBgTransformFooterLabel, actBgTransformInputLabel,
		actBgTransformListLabel, actBgTransformNth, actBgTransformWithNth,
		actBgTransformPointer, actBgTransformPreviewLabel, actBgTransformPrompt,
		actBgTransformQuery, actBgTransformSearch:
		return true
	default:
		return false
	}
}

// HostVersion returns the pinned upstream fzf version string.
func HostVersion() string {
	return "0.73.1"
}

// HostSlab holds per-worker reusable scoring buffers.
type HostSlab struct {
	slab *util.Slab
}

// NewHostSlab allocates a fresh per-worker scoring slab.
func NewHostSlab() *HostSlab {
	return &HostSlab{slab: util.MakeSlab(slab16Size, slab32Size)}
}

// SlabBytes returns the logical byte footprint of one HostSlab.
func SlabBytes() int64 {
	return int64(slab16Size)*2 + int64(slab32Size)*4
}

// HostMatchResult is the isolated match and ranking outcome for one record.
type HostMatchResult struct {
	Matched bool
	SortKey uint64
	Index   int32
	Output  string
}

// HostMatcher evaluates records against a compiled fzf query using immutable
// per-invocation scheme tables and sort criteria. Safe for concurrent Match
// calls across goroutines as long as each goroutine supplies its own HostSlab
// and ANSI cross-line continuity is not required (for --ansi streams, call
// Match sequentially on one HostANSIState).
type HostMatcher struct {
	opts        *Options
	scheme      *algo.Scheme
	criteria    []criterion
	pattern     *Pattern
	withNth     func([]Token, int32) string
	acceptNth   func([]Token, int32) string
	streaming   bool
	shouldSort  bool
	tac         bool
	headerLines int32
}

// HostANSIState tracks cross-line ANSI SGR continuity when --ansi is enabled.
type HostANSIState struct {
	line     *ansiState
	prevLine *ansiState
}

// NewHostMatcher compiles a HostMatcher for one invocation without touching any
// package-global scheme or sort state.
func NewHostMatcher(hostOpts *HostOptions, query string) (*HostMatcher, error) {
	if hostOpts == nil || hostOpts.Options == nil {
		return nil, errors.New("fzf host options required")
	}
	opts := hostOpts.Options
	scheme := algo.SchemeByName(hostOpts.Scheme)
	if scheme == nil {
		return nil, errors.New("unknown scoring scheme: " + hostOpts.Scheme)
	}
	criteria := slices.Clone(opts.Criteria)
	if len(criteria) == 0 {
		_, criteria, _ = parseScheme(hostOpts.Scheme)
	}

	forward := true
	withPos := false
	for idx := len(criteria) - 1; idx > 0; idx-- {
		switch criteria[idx] {
		case byChunk:
			withPos = true
		case byEnd:
			forward = false
		case byBegin:
			forward = true
		case byPathname:
			withPos = true
			forward = false
		}
	}

	fuzzyAlgo := scheme.FuzzyMatchV2
	if hostOpts.AlgoVersion == 1 {
		fuzzyAlgo = scheme.FuzzyMatchV1
	}

	pattern := buildPatternWithScheme(
		nil, nil, scheme, criteria,
		opts.Fuzzy, fuzzyAlgo, opts.Extended, opts.Case, opts.Normalize,
		forward, withPos, false, opts.Nth, opts.Delimiter,
		revision{}, []rune(query), nil, int32(opts.HeaderLines),
	)

	var withNth func([]Token, int32) string
	if opts.WithNth != nil {
		withNth = opts.WithNth(opts.Delimiter)
	}
	var acceptNth func([]Token, int32) string
	if opts.AcceptNth != nil {
		acceptNth = opts.AcceptNth(opts.Delimiter)
	}

	streaming := opts.Sort == 0 && !opts.Tac
	shouldSort := !streaming && pattern.sortable && !pattern.IsEmpty()

	return &HostMatcher{
		opts:        opts,
		scheme:      scheme,
		criteria:    criteria,
		pattern:     pattern,
		withNth:     withNth,
		acceptNth:   acceptNth,
		streaming:   streaming,
		shouldSort:  shouldSort,
		tac:         opts.Tac,
		headerLines: int32(opts.HeaderLines),
	}, nil
}

// Streaming reports whether filter output streams in input order without sorting.
func (m *HostMatcher) Streaming() bool { return m.streaming }

// ShouldSort reports whether matched items are ordered by fzf relevance criteria.
func (m *HostMatcher) ShouldSort() bool { return m.shouldSort }

// Tac reports whether ties (or unsorted items) are ordered in reverse input order.
func (m *HostMatcher) Tac() bool { return m.tac }

// IsEmptyQuery reports whether the compiled pattern matches every non-header item.
func (m *HostMatcher) IsEmptyQuery() bool { return m.pattern.IsEmpty() }

// HostTermKind classifies the match shape of a canonical parsed pattern term.
type HostTermKind int

const (
	HostTermFuzzy HostTermKind = iota
	HostTermExact
	HostTermExactBoundary
	HostTermPrefix
	HostTermSuffix
	HostTermEqual
)

// HostNecessaryTerm describes one positive, non-OR term from the compiled
// pattern that every matching record must satisfy.
type HostNecessaryTerm struct {
	Kind          HostTermKind
	Text          string
	CaseSensitive bool
}

// NecessaryTerms returns every single-branch, non-inverted term from the
// compiled pattern. A record that fails any returned term cannot match m.
func (m *HostMatcher) NecessaryTerms() []HostNecessaryTerm {
	if m == nil || m.pattern == nil || m.pattern.IsEmpty() {
		return nil
	}
	p := m.pattern
	if !p.extended {
		if len(p.text) == 0 {
			return nil
		}
		kind := HostTermFuzzy
		if !p.fuzzy {
			kind = HostTermExact
		}
		return []HostNecessaryTerm{{
			Kind:          kind,
			Text:          string(p.text),
			CaseSensitive: p.caseSensitive,
		}}
	}
	var out []HostNecessaryTerm
	for _, ts := range p.termSets {
		if len(ts) != 1 {
			continue
		}
		t := ts[0]
		if t.inv || len(t.text) == 0 {
			continue
		}
		var kind HostTermKind
		switch t.typ {
		case termFuzzy:
			kind = HostTermFuzzy
		case termExact:
			kind = HostTermExact
		case termExactBoundary:
			kind = HostTermExactBoundary
		case termPrefix:
			kind = HostTermPrefix
		case termSuffix:
			kind = HostTermSuffix
		case termEqual:
			kind = HostTermEqual
		default:
			continue
		}
		out = append(out, HostNecessaryTerm{
			Kind:          kind,
			Text:          string(t.text),
			CaseSensitive: t.caseSensitive,
		})
	}
	return out
}

// IsFirstFieldOnlyWithDefaultOrTabDelimiter reports whether the resolved fzf
// options (across argv, FZF_DEFAULT_OPTS, and FZF_DEFAULT_OPTS_FILE) restrict
// matching exclusively to field 1 with no --with-nth transformation and either
// the default AWK whitespace delimiter or a literal tab delimiter.
func (m *HostMatcher) IsFirstFieldOnlyWithDefaultOrTabDelimiter() bool {
	if m == nil || m.opts == nil || m.opts.WithNth != nil {
		return false
	}
	if len(m.opts.Nth) != 1 {
		return false
	}
	r := m.opts.Nth[0]
	if r.begin != 1 || r.end != 1 {
		return false
	}
	d := m.opts.Delimiter
	if d.IsAwk() {
		return true
	}
	return d.regex == nil && d.str != nil && *d.str == "\t"
}

// Match evaluates one input record at ordinal index using worker-owned slab
// and optional ansiState (used when --ansi is set).
func (m *HostMatcher) Match(raw []byte, index int32, slab *HostSlab, ansiState *HostANSIState) HostMatchResult {
	if index < m.headerLines {
		return HostMatchResult{}
	}
	item := m.buildItem(raw, index, ansiState)
	if m.pattern.IsEmpty() {
		return HostMatchResult{
			Matched: true,
			SortKey: 0,
			Index:   index,
			Output:  m.formatOutput(&item),
		}
	}
	var s *util.Slab
	if slab != nil {
		s = slab.slab
	}
	res, _, _ := m.pattern.MatchItem(&item, false, s)
	if res.item == nil {
		return HostMatchResult{}
	}
	key := uint64(res.points[0]) | uint64(res.points[1])<<16 | uint64(res.points[2])<<32 | uint64(res.points[3])<<48
	return HostMatchResult{
		Matched: true,
		SortKey: key,
		Index:   index,
		Output:  m.formatOutput(&item),
	}
}

func (m *HostMatcher) buildItem(data []byte, index int32, state *HostANSIState) Item {
	var item Item
	processANSI := func(buf []byte) (util.Chars, *[]ansiOffset) {
		if !m.opts.Ansi {
			return util.ToChars(buf), nil
		}
		var prev *ansiState
		if state != nil {
			state.prevLine = state.line
			prev = state.line
		}
		trimmed, offsets, newState := extractColor(string(buf), prev, nil)
		if state != nil {
			state.line = newState
		}
		return util.ToChars([]byte(trimmed)), offsets
	}

	if m.withNth == nil {
		item.text, item.colors = processANSI(data)
		item.text.Index = index
		return item
	}

	rawCopy := make([]byte, len(data))
	copy(rawCopy, data)
	tokens := Tokenize(string(rawCopy), m.opts.Delimiter)
	if m.opts.Ansi && len(tokens) > 1 {
		var tokenState *ansiState
		if state != nil && state.prevLine != nil {
			dup := *state.prevLine
			tokenState = &dup
		}
		for _, token := range tokens {
			prevTokenState := tokenState
			_, _, tokenState = extractColor(token.text.ToString(), tokenState, nil)
			if prevTokenState != nil {
				token.text.Prepend("\x1b[m" + prevTokenState.ToString())
			} else {
				token.text.Prepend("\x1b[m")
			}
		}
	}
	transformed := m.withNth(tokens, index)
	item.text, item.colors = processANSI([]byte(transformed))
	var maxColorOffset int32
	if item.colors != nil {
		for _, ansi := range *item.colors {
			if ansi.color.bg >= 0 {
				maxColorOffset = max(maxColorOffset, ansi.offset[1])
			}
		}
	}
	item.text.TrimTrailingWhitespaces(int(maxColorOffset))
	item.text.Index = index
	item.origText = &rawCopy
	return item
}

func (m *HostMatcher) formatOutput(item *Item) string {
	if m.acceptNth != nil {
		return item.acceptNth(m.opts.Ansi, m.opts.Delimiter, m.acceptNth)
	}
	return item.AsString(m.opts.Ansi)
}

// schemeAlgo returns the chosen matching algorithm over the tables of the
// chosen scoring scheme.
func (opts *Options) schemeAlgo() algo.Algo {
	scheme := algo.SchemeByName(opts.Scheme)
	if opts.algoV1 {
		return scheme.FuzzyMatchV1
	}
	return scheme.FuzzyMatchV2
}
