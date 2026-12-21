package graph

import (
	"go/token"
	"strings"
	"unicode"
	"unicode/utf8"
)

type visibilityKind uint8

const (
	visibilityModifier visibilityKind = iota
	visibilityGoExport
	visibilityLeadingUnderscore
	visibilityCaseAndUnderscore
	visibilityFirstCase
	visibilityLowercaseOnly
	visibilityLeadingLetter
)

type namePolicy struct {
	keywords        string
	caseInsensitive bool
	visibility      visibilityKind
	reject          func(original, next string) bool
}

// namePolicies defines identifier admissibility per editable provider using each
// language's own keyword grammar and visibility rules.
var namePolicies = map[string]namePolicy{
	"apex": {
		caseInsensitive: true,
		keywords:        "abstract after and as asc before begin break bulk by catch class commit continue convertcurrency delete desc do else enum exception extends false final finally for from future get global group having if implements import in insert instanceof interface into join like limit list map merge new not null nulls on or outer override package private protected public return rollback select set sort static super switch system testmethod then this throw trigger true try undelete update upsert using virtual webservice when where while with without",
	},
	"bash": {
		keywords: "if then else elif fi time for in until while do done case esac coproc select function",
	},
	"c": {
		visibility: visibilityLeadingLetter,
		keywords:   "auto break case char const continue default do double else enum extern float for goto if inline int long register restrict return short signed sizeof static struct switch typedef union unsigned void volatile while",
	},
	"c_sharp": {
		keywords: "abstract as base bool break byte case catch char checked class const continue decimal default delegate do double else enum event explicit extern false finally fixed float for foreach goto if implicit in int interface internal is lock long namespace new null object operator out override params private protected public readonly ref return sbyte sealed short sizeof stackalloc static string struct switch this throw true try typeof uint ulong unchecked unsafe ushort using virtual void volatile while",
	},
	"cairo": {
		keywords: "as break const continue crate else enum extern false fn for if impl in let loop match mod move mut nopanic of pub ref return self Self static struct super trait true type unsafe use where while",
	},
	"circom": {
		keywords: "component custom else for function if include input output parallel pragma public return signal template var while",
	},
	"clojure": {
		keywords: "def do fn if let loop monitor-enter monitor-exit new quote recur set! throw try var",
	},
	"commonlisp": {
		caseInsensitive: true,
		keywords:        "block catch eval-when flet function go if labels let let* load-time-value locally macrolet multiple-value-call multiple-value-prog1 progn progv quote return-from setq symbol-macrolet tagbody the throw unwind-protect nil t",
	},
	"cpp": {
		keywords: "alignas alignof and and_eq asm auto bitand bitor bool break case catch char char8_t char16_t char32_t class compl concept const consteval constexpr constinit const_cast continue co_await co_return co_yield decltype default delete do double dynamic_cast else enum explicit export extern false float for friend goto if inline int long mutable namespace new noexcept not not_eq nullptr operator or or_eq private protected public register reinterpret_cast requires return short signed sizeof static static_assert static_cast struct switch template this thread_local throw true try typedef typeid typename union unsigned using virtual void volatile wchar_t while xor xor_eq",
	},
	"dart": {
		visibility: visibilityLeadingUnderscore,
		keywords:   "assert break case catch class const continue default do else enum extends false final finally for if in is new null rethrow return super switch this throw true try var void while with",
	},
	"dockerfile": {},
	"elixir": {
		visibility: visibilityCaseAndUnderscore,
		keywords:   "after and catch do else end false fn in nil not or rescue true when",
	},
	"go": {
		visibility: visibilityGoExport,
		reject: func(_, next string) bool {
			return token.IsKeyword(next) || next == "_" || next == "init"
		},
	},
	"groovy": {
		keywords: "as assert break case catch class const continue def default do else enum extends false finally for goto if implements import in instanceof interface new null package return super switch this throw trait true try var while",
	},
	"hack": {
		keywords: "abstract array as async await break case catch class clone const continue default do echo else elseif empty enddeclare endfor endforeach endif endswitch endwhile enum eval exit extends false final finally fn for foreach function global goto if implements include include_once instanceof insteadof interface isset list match namespace new null or print private protected public readonly require require_once return static switch this throw trait true try unset use var while xor yield",
	},
	"hcl":  {},
	"html": {},
	"java": {
		keywords: "abstract assert boolean break byte case catch char class const continue default do double else enum extends false final finally float for goto if implements import instanceof int interface long native new null package private protected public return short static strictfp super switch synchronized this throw throws transient true try void volatile while",
	},
	"javascript": {
		keywords: "await break case catch class const continue debugger default delete do else enum export extends false finally for function if implements import in instanceof interface let new null package private protected public return static super switch this throw true try typeof var void while with yield",
	},
	"json": {},
	"jsonnet": {
		keywords: "assert else error false for function if import importstr importbin in local null tailstrict then self super true",
	},
	"julia": {
		keywords: "baremodule begin break catch const continue do else elseif end export false finally for function global if import let local macro module quote return struct true try using while",
	},
	"kotlin": {
		keywords: "as break class continue do else false for fun if in interface is null object package return super this throw true try typealias typeof val var when while",
	},
	"lua": {
		keywords: "and break do else elseif end false for function goto if in local nil not or repeat return then true until while",
	},
	"move": {
		keywords: "abort acquires as break const continue copy else false fun friend if invariant let loop module move mut native public return spec struct true use while",
	},
	"ocaml": {
		visibility: visibilityLowercaseOnly,
		keywords:   "and as assert asr begin class constraint do done downto else end exception external false for fun function functor if in include inherit initializer land lazy let lor lsl lsr lxor match method mod module mutable new nonrec object of open or private rec sig struct then to true try type val virtual when while with",
	},
	"perl": {
		keywords: "continue do else elsif for foreach given goto if last local my next our package redo return sub unless until use when while",
	},
	"php": {
		caseInsensitive: true,
		keywords:        "abstract and array as break callable case catch class clone const continue declare default die do echo else elseif empty enddeclare endfor endforeach endif endswitch endwhile eval exit extends final finally fn for foreach function global goto if implements include include_once instanceof insteadof interface isset list match namespace new or print private protected public readonly require require_once return static switch throw trait try unset use var while xor yield",
	},
	"powershell": {
		caseInsensitive: true,
		keywords:        "begin break catch class continue data define do dynamicparam else elseif end enum exit filter finally for foreach from function hidden if in inlinescript parallel param process return sequence switch throw trap try until using var while workflow",
	},
	"proto": {
		keywords: "syntax option message package enum service rpc returns import repeated reserved oneof extensions required optional string bytes map bool double float int32 int64 uint32 uint64 sint32 sint64 fixed32 fixed64 sfixed32 sfixed64",
	},
	"python": {
		visibility: visibilityLeadingUnderscore,
		keywords:   "False None True and as assert async await break class continue def del elif else except finally for from global if import in is lambda nonlocal not or pass raise return try while with yield",
	},
	"ql": {
		keywords: "and any as asc avg boolean by class concat count date desc else exists false float forall forex from import in instanceof int max min module new none not or order predicate private rank result select strictconcat strictcount strictsum string sum super this true where",
	},
	"r": {
		keywords: "if else repeat while function for in next break TRUE FALSE NULL Inf NaN NA NA_integer_ NA_real_ NA_complex_ NA_character_",
	},
	"ruby": {
		visibility: visibilityFirstCase,
		keywords:   "BEGIN END alias and begin break case class def defined? do else elsif end ensure false for if in module next nil not or redo rescue retry return self super then true undef unless until when while yield",
	},
	"rust": {
		keywords: "as break const continue crate else enum extern false fn for if impl in let loop match mod move mut pub ref return self Self static struct super trait true type unsafe use where while async await dyn abstract become box do final macro override priv typeof unsized virtual yield try",
	},
	"scala": {
		keywords: "abstract case catch class def do else extends false final finally for forSome if implicit import lazy match new null object override package private protected return sealed super this throw trait true try type val var while with yield",
	},
	"scheme": {
		keywords: "and begin case cond define delay do if lambda let let* letrec or quasiquote quote set! syntax-rules unquote unquote-splicing",
	},
	"solidity": {
		keywords: "abstract after alias apply auto break case catch constant continue copyof default define delete do else emit enum external fallback false final fixed for function immutable implements import in indexed inline interface internal is let mapping match memory mutable new null of override partial payable pragma private promise public pure receive reference relocatable return returns revert sealed sizeof static storage struct super supports switch this throw true try typedef typeof unchecked using var view virtual while",
	},
	"swift": {
		keywords: "associatedtype class deinit enum extension fileprivate func import init inout internal let open operator private precedencegroup protocol public rethrows static struct subscript typealias var break case catch continue default defer do else fallthrough for guard if in repeat return switch throw where while Any as false is nil self Self super true try",
	},
	"typescript": {
		keywords: "await break case catch class const continue debugger default delete do else enum export extends false finally for function if implements import in instanceof interface let new null package private protected public return static super switch this throw true try typeof var void while with yield",
	},
	"vue": {
		keywords: "await break case catch class const continue debugger default delete do else enum export extends false finally for function if implements import in instanceof interface let new null package private protected public return static super switch this throw true try typeof var void while with yield",
	},
	"xml": {
		reject: func(_, next string) bool {
			return strings.HasPrefix(strings.ToLower(next), "xml")
		},
	},
	"yaml": {},
}

func (p namePolicy) allows(original, next string) bool {
	if !identifier(next) || original == next {
		return false
	}
	if p.caseInsensitive && strings.EqualFold(original, next) {
		return false
	}
	if p.keywords != "" {
		candidate := next
		if p.caseInsensitive {
			candidate = strings.ToLower(next)
		}
		if has(p.keywords, candidate) {
			return false
		}
	}
	if p.reject != nil && p.reject(original, next) {
		return false
	}
	origFirst, _ := utf8.DecodeRuneInString(original)
	nextFirst, _ := utf8.DecodeRuneInString(next)
	switch p.visibility {
	case visibilityModifier:
		return true
	case visibilityGoExport:
		return token.IsExported(original) == token.IsExported(next)
	case visibilityLeadingUnderscore:
		return strings.HasPrefix(original, "_") == strings.HasPrefix(next, "_")
	case visibilityCaseAndUnderscore:
		return strings.HasPrefix(original, "_") == strings.HasPrefix(next, "_") && unicode.IsUpper(origFirst) == unicode.IsUpper(nextFirst)
	case visibilityFirstCase:
		return unicode.IsUpper(origFirst) == unicode.IsUpper(nextFirst)
	case visibilityLowercaseOnly:
		return !unicode.IsUpper(nextFirst)
	case visibilityLeadingLetter:
		return unicode.IsLetter(nextFirst)
	}
	return true
}
