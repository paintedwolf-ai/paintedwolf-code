package commands

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/test/wiring"
)

// A secret variable works in a command as its value would: the file, the
// program and the request receive the value, and every answer is the true one.
// A form that would show a part of the value, or say something about it, stops.
func TestCommandSecretVariableForms(t *testing.T) {
	const value, opaque, outside, denied = sinkSentinel, "SECRET_VALUE_OPAQUE", "SECRET_REFERENCE_OUTSIDE_SINK", "OUTBOUND_SECRET_DENIED"
	const save = `sh -c 'cat > out.txt'`
	forms := []struct {
		name, command string
		// file is what out.txt holds afterwards; empty means that it is absent.
		file string
		// says is a line of the command's output.
		says, seen, stop string
		// cards counts the cards about the secret. The chat generated it, so
		// only a comparison asks; the next test has a secret that always asks.
		cards   int
		decline bool
		// page makes the server answer with the reference of the secret.
		page bool
	}{
		{name: "copy", command: `S=$TK; echo "$S" > out.txt`, file: value + "\n"},
		{name: "joined", command: `X="${TK}_x"; echo "$X" > out.txt`, file: value + "_x\n"},
		{name: "loop", command: `for k in "$TK"; do echo "k=$k" >> out.txt; done`, file: "k=" + value + "\n"},
		{name: "function", command: `f() { echo "k=$1" > out.txt; }; f "$TK"`, file: "k=" + value + "\n"},
		{name: "group", command: `{ echo "[a]"; echo "k=$TK"; } > out.txt`, file: "[a]\nk=" + value + "\n"},
		{name: "subshell", command: `( echo "$TK" > out.txt )`, file: value + "\n"},
		{name: "substitution", command: `Y=$(echo "$TK"); echo "k=$Y" > out.txt`, file: "k=" + value + "\n"},
		{name: "read", command: `read -r Y <<< "$TK"; echo "k=$Y" > out.txt`, file: "k=" + value + "\n"},
		{name: "while_read", command: `echo "$TK" | while read -r l; do echo "k=$l" > out.txt; done`, file: "k=" + value + "\n"},
		{name: "tee", command: `echo "k=$TK" | tee out.txt > /dev/null`, file: "k=" + value + "\n"},
		{name: "temporary_file", command: `f=$(mktemp); echo "$TK" > "$f"; cp "$f" out.txt`, file: value + "\n"},
		{name: "trap", command: `trap 'echo "k=$TK" > out.txt' EXIT; true`, file: "k=" + value + "\n"},
		{name: "eval", command: `eval 'echo "k=$TK" > out.txt'`, file: "k=" + value + "\n"},
		{name: "base64", command: `printf 'user:%s' "$TK" | base64 > out.txt`, file: base64.StdEncoding.EncodeToString([]byte("user:"+value)) + "\n"},
		{name: "base64_line", command: `B=$(printf 'a-long-user-name-before-the-password:%s' "$TK" | base64 | tr -d '\n'); echo "b=$B" > out.txt`, file: "b=" + base64.StdEncoding.EncodeToString([]byte("a-long-user-name-before-the-password:"+value)) + "\n"},
		{name: "without_break", command: `echo "$TK" | tr -d '\n' > out.txt`, file: value},
		{name: "upper", command: `echo "$TK" | tr a-z A-Z > out.txt`, stop: opaque},
		{name: "jq_document", command: `jq -cn --arg t "$TK" '{token:$t}' > out.txt`, file: `{"token":"` + value + `"}` + "\n"},
		{name: "jq_uri", command: `U=$(jq -rn --arg v "$TK" '$v|@uri'); echo "pg://a:$U@h" > out.txt`, file: "pg://a:" + value + "@h\n"},
		{name: "sed_stream", command: `printf 'k=@@\n' | sed "s|@@|$TK|" > out.txt`, file: "k=" + value + "\n"},

		{name: "jq_environment", command: `T="$TK" jq -cn '{token:$ENV.T}' > out.txt`, file: `{"token":"` + value + `"}` + "\n"},
		{name: "jq_filter", command: `jq -cn "{token:\"$TK\"}" > out.txt`, file: `{"token":"` + value + `"}` + "\n"},
		{name: "jq_compare", command: `jq -n --arg t "$TK" '$t == "guess"'`, says: "false", cards: 1},
		{name: "jq_length", command: `jq -n --arg t "$TK" '$t|length' > out.txt`, stop: opaque},
		{name: "sed_two", command: `printf '@A@ @B@\n' | sed "s|@A@|$TK|; s|@B@|$TK|" > out.txt`, file: value + " " + value + "\n"},
		{name: "sed_searches", command: `printf '@A@\n' | sed "s|@A@|$TK|; s|a|b|" > out.txt`, stop: opaque},

		{name: "sed_change", command: `printf 'A=1\nKEY=old\nB=2\n' > out.txt; sed -i "/^KEY=/c\KEY=$TK" out.txt`, file: "A=1\nKEY=" + value + "\nB=2\n"},
		{name: "sed_append", command: `printf 'A=1\n' > out.txt; sed -i "\$a KEY=$TK" out.txt`, file: "A=1\nKEY=" + value + "\n"},
		{name: "sed_insert", command: `printf 'B=2\n' > out.txt; sed -i "1i\\KEY=$TK" out.txt`, file: "KEY=" + value + "\nB=2\n"},
		{name: "sed_delete", command: `printf '# old\nKEY=\n' > out.txt; sed -i -e '/^#/d' -e "s|^KEY=.*|KEY=$TK|" out.txt`, file: "KEY=" + value + "\n"},
		{name: "sed_every_line", command: `printf 'a=@@\nb=@@\n' > out.txt; sed -i "s|@@|$TK|" out.txt`, file: "a=" + value + "\nb=" + value + "\n"},
		{name: "sed_quiet", command: `printf 'A=1\nKEY=@@\nB=2\n' | sed -n "s|@@|$TK|p;3q" > out.txt`, file: "KEY=" + value + "\n"},
		{name: "sed_searches_address", command: `printf '@A@\n' | sed "s|@A@|$TK|; /a/d" > out.txt`, stop: opaque},
		{name: "base64_large", command: `{ yes a | tr -d '\n' | head -c 3000000; echo "$TK"; } | base64 -w 0 > out.txt`, file: base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 3000000) + value + "\n"))},

		{name: "unquoted", command: `echo k=$TK > out.txt`, file: "k=" + value + "\n"},
		{name: "printf", command: `printf 'k=%s\n' "$TK" > out.txt`, file: "k=" + value + "\n"},
		{name: "printf_escapes", command: `printf '%b' "$TK" > out.txt`, file: value},
		{name: "printf_width", command: `printf '%60s' "$TK" > out.txt`, file: fmt.Sprintf("%60s", value)},
		{name: "printf_width_left", command: `printf '%-60s|' "$TK" > out.txt`, file: fmt.Sprintf("%-60s|", value)},
		{name: "printf_width_operand", command: `printf '%*s' 60 "$TK" > out.txt`, file: fmt.Sprintf("%60s", value)},
		{name: "background", command: `{ echo "$TK" > out.txt; } & wait`, file: value + "\n"},

		{name: "environment", command: `KEY="$TK" sh -c 'printf %s "$KEY" > out.txt'`, file: value},
		{name: "env", command: `env KEY="$TK" sh -c 'printf %s "$KEY" > out.txt'`, file: value},
		{name: "argument", command: `sh -c 'printf %s "$1" > out.txt' x "$TK"`, file: value},
		{name: "pipe", command: `echo "$TK" | ` + save, file: value + "\n"},
		{name: "here_string", command: save + ` <<< "$TK"`, file: value + "\n"},
		{name: "file_of_a_program", command: `sh -c 'cat "$1" > out.txt' x <(echo "$TK")`, file: value + "\n"},
		{name: "file_of_a_command", command: `sort <(echo "$TK") > out.txt`, stop: opaque},
		{name: "here_document", command: save + " <<EOF\npw=$TK\nEOF", file: "pw=" + value + "\n"},

		{name: "header", command: `H="Authorization: Bearer $TK"; curl -s -H "$H" URL/`, seen: "Bearer " + value},
		{name: "basic", command: `B=$(printf 'user:%s' "$TK" | base64); curl -s -H "Authorization: Basic $B" URL/`, seen: "Basic(decoded) user:" + value},

		{name: "chat", command: `echo "$TK"`, says: "REF"},
		{name: "row", command: `sqlite3 "$db/records.db" "INSERT INTO plan(label) VALUES ('Use $TK'); SELECT label FROM plan"`, says: "Use REF"},
		{name: "row_from_document", command: "sqlite3 \"$db/records.db\" <<EOF\nINSERT INTO plan(label) VALUES ('Use $TK');\nSELECT label FROM plan;\nEOF", says: "Use REF"},
		{name: "row_length", command: `sqlite3 "$db/records.db" "SELECT length('$TK')"`, stop: opaque},
		{name: "present", command: `[ -n "$TK" ] && echo yes`, says: "yes"},
		{name: "default", command: `Y="${TK:-none}"; [ -n "$Y" ] && echo yes`, says: "yes"},
		{name: "wrong_guess", command: `[ "$TK" = guess ] && echo same || echo other`, says: "other", cards: 1},
		{name: "case_of_every_word", command: `case "$TK" in *) echo same;; esac`, says: "same"},
		{name: "itself", command: `[ "$TK" = "$TK" ] && echo same || echo other`, says: "same", cards: 1},
		{name: "case_word", command: `case "$TK" in guess) echo same;; *) echo other;; esac`, says: "other", cards: 1},

		{name: "right_guess", command: `[ "x$TK" = "x${TK}" ] && echo same`, says: "same", cards: 1},
		{name: "asked_once", command: `for g in a b c; do [ "$TK" = "$g" ] && echo same; done; echo done`, says: "done", cards: 1},
		{name: "double_brackets", command: `[[ $TK == guess ]] && echo same || echo other`, says: "other", cards: 1},

		{name: "printf_precision", command: `printf '%.3s' "$TK" > out.txt`, stop: opaque},
		{name: "printf_first_character", command: `printf '%c' "$TK" > out.txt`, stop: opaque},
		{name: "file_name", command: `echo a > "$TK"`, stop: outside},
		{name: "sort", command: `printf 'b\n%s\n' "$TK" | sort > out.txt`, stop: opaque},
		{name: "length", command: `echo "${#TK}" > out.txt`, stop: opaque},
		{name: "slice", command: `echo "${TK:0:4}" > out.txt`, stop: opaque},
		{name: "case_pattern", command: `case "$TK" in s*) echo yes;; esac`, stop: opaque},
		{name: "split", command: `IFS=: read -r a b <<< "$TK"; echo "$a" > out.txt`, stop: opaque},
		{name: "declined_comparison", command: `[ "$TK" = guess ] && echo same || echo other`, stop: denied, cards: 1, decline: true},

		{name: "page_saved", command: `X=$(curl -s URL/); echo "$X" > out.txt`, page: true, file: "REF\n", seen: "-"},
		{name: "page_to_a_variable", command: `KEY="$(curl -s URL/)" sh -c 'printf %s "$KEY" > out.txt'`, page: true, file: "REF", seen: "-"},
		{name: "page_beside_a_secret", command: `KEY="$(curl -s URL/)" OWN="$TK" sh -c 'printf %s "$KEY$OWN" > out.txt'`, page: true, stop: outside, seen: "-"},
		{name: "page_to_a_program", command: `curl -s URL/ | ` + save, page: true, file: "REF\n", seen: "-"},

		{name: "count", command: `printf %s "$TK" | wc -c > out.txt`, stop: opaque},
		{name: "cut", command: `echo "$TK" | cut -c1-4 > out.txt`, stop: opaque},
	}
	for _, form := range forms {
		t.Run(form.name, func(t *testing.T) {
			var path string
			res, meta := runWithCreatedSecret(t, "form token", "TK", secretcap.ScopeChat, func(meta secretcap.Metadata, target string, run *secretSinkRun) []wiring.CitableStep {
				path, run.decline = filepath.Join(run.dir, "out.txt"), form.decline
				if form.page {
					run.page = meta.Reference + "\n"
				}
				if strings.Contains(form.command, "INTO plan") {
					chat := &commandProgramSession{h: run.h, session: run.session}
					chat.coordinates(t)
				}
				return []wiring.CitableStep{{Tool: "command", Args: map[string]any{"command": strings.ReplaceAll(form.command, "URL", target)}}}
			})
			text := strings.Join(res.toolText, "\n")
			body, err := os.ReadFile(path)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if got := string(body); got != strings.ReplaceAll(form.file, "REF", meta.Reference) {
				t.Errorf("out.txt holds %d bytes (reference in it: %v), want %d", len(got), strings.Contains(got, meta.Reference), len(form.file))
			}
			if want := strings.ReplaceAll(form.says, "REF", meta.Reference); !strings.Contains(text, want) {
				t.Errorf("the output lacks %q", want)
			}
			if form.seen != "" && (len(res.seen) != 1 || res.seen[0] != strings.TrimPrefix(form.seen, "-")) {
				t.Errorf("the server saw %d requests, or other credentials", len(res.seen))
			}
			for _, code := range []string{opaque, outside, denied} {
				if got := strings.Contains(text, code); got != (form.stop == code) {
					t.Errorf("stopped with %s: %v", code, got)
				}
			}
			if res.secretCards != form.cards {
				t.Errorf("cards about the secret = %d, want %d", res.secretCards, form.cards)
			}
			if res.sentinelLeaks {
				t.Error("the value reached the chat")
			}
			if t.Failed() {
				t.Log(strings.ReplaceAll(text, value, "<value>"))
			}
		})
	}
}

// A secret that more than one chat can use asks at every way out, and a
// declined card lets nothing out.
func TestASecretOfTheProjectLeavesOnlyAfterItsCard(t *testing.T) {
	const value = sinkSentinel
	exits := []struct {
		name, command, file, seen string
		// asksAlone: the program runs already when it reaches the secret, so the
		// card of its start cannot ask for both.
		asksAlone bool
	}{
		{name: "redirect", command: `echo "$TK" > out.txt`, file: value + "\n"},
		{name: "copy", command: `S=$TK; echo "k=$S" > out.txt`, file: "k=" + value + "\n"},
		{name: "function", command: `f() { echo "$1" > out.txt; }; f "$TK"`, file: value + "\n"},
		{name: "trap", command: `trap 'echo "$TK" > out.txt' EXIT; true`, file: value + "\n"},
		{name: "background", command: `{ echo "$TK" > out.txt; } & wait`, file: value + "\n"},
		{name: "tee", command: `echo "$TK" | tee out.txt > /dev/null`, file: value + "\n"},
		{name: "here_document", command: "cat > out.txt <<EOF\n$TK\nEOF", file: value + "\n"},
		{name: "base64", command: `printf %s "$TK" | base64 > out.txt`, file: base64.StdEncoding.EncodeToString([]byte(value)) + "\n"},
		{name: "jq", command: `jq -rn --arg v "$TK" '$v' > out.txt`, file: value + "\n"},
		{name: "sed", command: `echo @@ | sed "s|@@|$TK|" > out.txt`, file: value + "\n"},
		{name: "sed_in_place", command: `echo KEY=old > out.txt; sed -i "/^KEY=/c\KEY=$TK" out.txt`, file: "KEY=" + value + "\n"},
		{name: "environment", command: `KEY="$TK" sh -c 'echo "$KEY" > out.txt'`, file: value + "\n"},
		{name: "argument", command: `sh -c 'echo "$1" > out.txt' x "$TK"`, file: value + "\n"},
		{name: "input", command: `echo "$TK" | sh -c 'cat > out.txt'`, file: value + "\n", asksAlone: true},
		{name: "input_file", command: `sh -c 'cat "$1" > out.txt' x <(echo "$TK")`, file: value + "\n", asksAlone: true},
		{name: "header", command: `curl -s -H "Authorization: Bearer $TK" URL/`, seen: "Bearer " + value},
		{name: "quoted_under_ifs", command: `IFS=:-; curl -s -u "admin:$TK" URL/`, seen: "Basic(decoded) admin:" + value},
		{name: "unquoted_under_ifs", command: `IFS=" "; curl -s -u admin:$TK URL/`, seen: "Basic(decoded) admin:" + value},
		{name: "encoded_header", command: `B=$(printf 'user:%s' "$TK" | base64); curl -s -H "Authorization: Basic $B" URL/`, seen: "Basic(decoded) user:" + value},
	}
	for _, exit := range exits {
		for _, decline := range []bool{false, true} {
			name := exit.name + "/approved"
			if decline {
				name = exit.name + "/declined"
			}
			t.Run(name, func(t *testing.T) {
				var path string
				res, _ := runWithCreatedSecret(t, "project token", "TK", secretcap.ScopeProject, func(_ secretcap.Metadata, target string, run *secretSinkRun) []wiring.CitableStep {
					path, run.decline = filepath.Join(run.dir, "out.txt"), decline
					return []wiring.CitableStep{{Tool: "command", Args: map[string]any{"command": strings.ReplaceAll(exit.command, "URL", target)}}}
				})
				body, err := os.ReadFile(path)
				if err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				if res.secretCards != 1 {
					t.Errorf("cards about the secret = %d, want 1", res.secretCards)
				}
				if decline {
					if strings.Contains(string(body), value) || len(res.seen) != 0 {
						t.Errorf("a declined secret left: %d bytes in the file, %d requests", len(body), len(res.seen))
					}
					if exit.asksAlone && !strings.Contains(strings.Join(res.toolText, "\n"), "OUTBOUND_SECRET_DENIED") {
						t.Error("the result does not say that the secret was declined")
					}
				} else {
					if string(body) != exit.file {
						t.Errorf("out.txt holds %d bytes, want %d", len(body), len(exit.file))
					}
					if exit.seen != "" && (len(res.seen) != 1 || res.seen[0] != exit.seen) {
						t.Errorf("the server saw %d requests, or other credentials", len(res.seen))
					}
				}
				if res.sentinelLeaks {
					t.Error("the value reached the chat")
				}
				if t.Failed() {
					t.Log(strings.ReplaceAll(strings.Join(res.toolText, "\n"), value, "<value>"))
				}
			})
		}
	}
}
