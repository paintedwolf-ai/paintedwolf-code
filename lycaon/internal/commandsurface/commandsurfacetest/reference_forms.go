package commandsurfacetest

// Reference stands for the variable reference in ReferenceForms.
const Reference = "@"

// ReferenceForms puts a variable reference at each place of a program that can
// hold one. The contract reference-forms-cover-the-grammar requires a form for
// every such place the plan's types have.
func ReferenceForms() []string {
	return []string{
		`echo @`, `echo a@b`, `echo "a/@/b"`, `@ x`, `echo ~@`, `echo \@`, `echo x=@`, `echo @/*.go`,
		`echo {@,b}`, `echo a{@/c,{b,@}}d`, `echo {@,/etc}/{x,"y z"}`, `echo {1..2}@`,
		`x=@; echo "$x"`, `x=a:@; echo "$x"`, `x=1; x+=@; echo "$x"`, `x=@ fail 0`,
		`x=(@ b); echo "${x[@]}"`, `x=(a b); x[@]=c; echo "${x[0]}"`,
		`export x=@; fail 0`, `export "x=@"; fail 0`,
		`echo a > @`, `echo a >> @/b`, `cat < @`, `cat <<< @`, "cat <<END\n@ b\nEND", "cat <<END\n${x:-@}\nEND",
		`echo $(echo @)`, `echo "$(echo @)"`, "echo `echo @`", "echo \"`echo @`\"", `cat <(echo @)`,
		`echo ${x:-@}`, `echo "${x:-@}"`, `x=/w/w; echo ${x#@}`, `x=/w/w; echo ${x/@/z}`, `x=/w/w; echo "${x//@/z}"`, `x=abc; echo ${x/b/@}`,
		`x=(a b); echo ${x[@]}`, `x=abc; echo ${x:@}`, `x=abc; echo ${x:0:@}`, `echo ${x:-$(echo @)}`,
		`echo $(( @ ))`, `echo $(( -@ ))`, `echo $(( 4@ + 1 ))`, `echo $(( 1 + @ ))`, `(( @ )); echo $?`, `echo $(( $(echo @) + 1 ))`,
		`[[ @ == /* ]] && echo yes`, `[[ /w == @ ]] && echo yes`, `[[ /w =~ @ ]] && echo yes`, `[[ ! ( -n @ ) ]] || echo yes`, `[[ -z @ || -n $(echo @) ]] && echo yes`,
		`if [[ -n @ ]]; then echo @; fi`, `if false; then :; elif echo @; then echo b; fi`, `if false; then :; else echo @; fi`,
		`x=1; while [[ $x == 1 ]]; do x=@; echo "$x"; done`, `while [[ -z @ ]]; do :; done; echo b`,
		`for x in @ b; do echo "$x"; done`, `for x in a; do echo @; done`,
		`case @ in /*) echo @;; esac`, `case /w in @) echo yes;; *) echo no;; esac`,
		`f() { echo @ "$1"; }; f @`, `{ echo @; }`, `( cd @; echo @ )`, `echo @ | cat`, `echo a | cat - @`, `true && echo @`, `time echo @`,
		`trap 'echo @' EXIT; echo b`, `eval 'echo @'`,
	}
}
