// Package commandprogram evaluates portable command programs: the bash-shaped
// source an agent submits through the command tool.
//
// # Why a language and not a shell
//
// The host must admit, review and record every effect a program has; a shell
// would run statements the host never saw. The evaluator instead walks a
// frozen, typed plan from commandsurface and dispatches each reached simple
// command itself: catalogued utilities bind through the catalog to their
// owning operation, and other programs go to the confined process launcher.
// An unsupported form refuses with a typed code; it never falls back to an
// installed binary or a shell.
//
// # Effect model
//
// Package membership creates no owner and no authority. A binding invokes the
// owning subsystem's complete lifecycle, including admission, approval,
// effects, evidence and recovery, for each statement when it is reached. The
// ports in ports.go (Expander, ProgramRecorder, OutputPublication and the
// dispatch ports) keep storage and domain logic outside this package.
//
// Programs are not transactions. Earlier effects remain when a later
// statement is refused, and the outcome reports which completed.
//
// Status follows the shell, except where the shell would hide a host fact:
//
//   - There is no implicit set -e. An ordinary non-zero status stays data
//     that conditionals and sequences can handle.
//   - OutcomeLatch keeps the first typed host stop: refusal, interruption,
//     owner conflict, an exhausted ceiling or incomplete required input. A
//     latched stop prevents later expansion and effects, and no exit status
//     masks it.
//   - A pipeline settles to the rightmost non-zero stage. Expected consumer
//     closure is recognized only from a typed close fact bound to adjacent
//     executions, so it cannot hide another producer's failure.
//   - Completeness and publication eligibility are separate from status. A
//     complete native comparison may publish with status 1; an unclassified
//     external status 1 may not.
//   - A substitution that fails or is refused prevents the launch containing
//     it. Expanded values are data: metacharacters, substitution syntax and
//     secret reference tokens in a value never become syntax.
//   - An input process substitution whose reader has finished is canceled when
//     its statement ends rather than left running in the background.
//
// Stages exchange exact bytes through metered pipes. Screening happens where
// output is delivered or retained, never between stages, and a preview,
// digest or truncation notice is never a pipeline source.
//
// When every live statement and job is blocked, the evaluator reports a
// WaitState (the waiting statement, the earliest timer wake and the exact job
// handles) so the host can park the call instead of holding a turn.
//
// # Catalog
//
// The command language catalog in
// lycaon/config/packs/painted-wolf/platform/tools/command-language-v1/ is the
// source of syntax, utility grammar, effect modes and every numeric bound;
// toolcontract.ReadOnlyLanguageV1 serves its generated copy, and nothing here
// restates a limit. Resource use is charged to one aggregate
// toolcontract.ProgramMemory account shared by the parser, snapshots,
// expansion, predicates, streams and dispatch.
//
// The design is in docs/tools.md, sections "Command programs" and
// "Long-running work".
package commandprogram
