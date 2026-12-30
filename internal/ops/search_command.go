package ops

import (
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/skir-hz/ghosthand/internal/embedassets"
	"github.com/skir-hz/ghosthand/internal/pytext"
)

// Exit codes of the search command when no suitable tool exists. Search tools use 0, 1, and 2.
const (
	exitNoSearchTool     = 69 // EX_UNAVAILABLE.
	exitGlobsUnsupported = 70
)

// searchQuery is what to search for. It applies to all targets of a request.
type searchQuery struct {
	pattern       string
	regex         bool
	ignoreCase    bool
	includeHidden bool
	globs         []string
	// frameSep separates the file name from the line number in the output of the grep fallback, because
	// not every awk can print a NUL. It must not occur in file names or in the output.
	frameSep string
}

// searchTarget is one resolved file or directory.
type searchTarget struct {
	path       string // Canonical absolute path.
	isAbsolute bool   // The request named an absolute path, so results are absolute as well.
	isFile     bool
}

// needle is the quoted pattern.
func (q searchQuery) needle() string { return pytext.ShellQuote(q.pattern) }

// foldsLiteral reports whether awk has to ignore the case. It only looks for literal patterns.
func (q searchQuery) foldsLiteral() bool { return q.ignoreCase && !q.regex }

// windowPattern is the pattern around which awk cuts long lines. It cannot find a regular expression.
func (q searchQuery) windowPattern() string {
	if q.regex {
		return "''"
	}
	return q.needle()
}

func (q searchQuery) awkEnv() string {
	env := "GHOSTHAND_PATTERN=" + q.windowPattern() + " "
	if q.foldsLiteral() {
		env = "GHOSTHAND_ICASE=1 " + env
	}
	return env
}

// grepFlags selects the pattern syntax for git grep and grep.
func (q searchQuery) grepFlags() string {
	flags := "-F"
	if q.regex {
		flags = "-E"
	}
	if q.ignoreCase {
		flags += " -i"
	}
	return flags
}

func awkScript(name string) string { return pytext.ShellQuote(embedassets.MustScript(name)) }

// wrapWindow shortens long lines of producer around the match, already on the target, so that they do
// not use up the output limit. It keeps the exit status of the producer unless awk itself fails; a plain
// POSIX shell has no pipefail.
func (q searchQuery) wrapWindow(producer string) string {
	return `exec 3>&1; rc=$( ( { ` + producer + `; echo "P$?" >&4; } | ` +
		`{ ` + q.awkEnv() + `awk ` + awkScript("search_window.awk") + ` >&3; ` +
		`arc=$?; [ "$arc" -eq 0 ] || echo "A$arc" >&4; } ) 4>&1 ); ` +
		`gh_p=""; gh_a=""; ` +
		`for gh_tok in $rc; do case "$gh_tok" in A*) gh_a=${gh_tok#A};; P*) gh_p=${gh_tok#P};; esac; done; ` +
		`if [ -n "$gh_a" ]; then exit "$gh_a"; fi; ` +
		`exit "${gh_p:-2}"`
}

// buildSearchCommand returns the command that searches target, and the directory to run it in. It uses
// the first available of rg, git grep, and grep, without extra round trips to find out.
func buildSearchCommand(root string, target searchTarget, q searchQuery, cleanPath string) (command, cwd string) {
	cwd = root
	rel := "."
	scopeParts := pathParts(strings.TrimPrefix(target.path, "/"))
	switch {
	case !target.isAbsolute:
		rel = relativeTo(target.path, root)
		scopeParts = pathParts(rel)
	case target.isFile:
		cwd, rel = path.Dir(target.path), path.Base(target.path)
	default:
		cwd = target.path
	}
	// Naming a hidden directory is a request to search it.
	hidden := q.includeHidden || slices.ContainsFunc(scopeParts, func(part string) bool { return strings.HasPrefix(part, ".") })
	excludeDotGit := hidden && !slices.Contains(scopeParts, ".git")
	scopePath := "."
	if rel != "." {
		scopePath = "./" + rel
	}

	grep := "exit " + strconv.Itoa(exitGlobsUnsupported)
	if len(q.globs) == 0 {
		grep = q.grepCommand(scopePath, target.isFile, hidden, excludeDotGit)
	}
	setup := ""
	if cleanPath != "" {
		setup = "export PATH=" + pytext.ShellQuote(cleanPath) + "; "
	}
	return setup +
		"if command -v rg >/dev/null 2>&1; then " + embedassets.MustScript("probe_rg_caps.sh") +
		q.wrapWindow(q.rgProducer(rel, scopePath, target, hidden, excludeDotGit)) + "; " +
		"elif command -v git >/dev/null 2>&1; then " + embedassets.MustScript("probe_git_grep_caps.sh") +
		q.wrapWindow(q.gitProducer(rel, target.isFile, hidden)) + "; " +
		"elif command -v grep >/dev/null 2>&1; then " + grep + "; " +
		"else exit " + strconv.Itoa(exitNoSearchTool) + "; fi", cwd
}

func (q searchQuery) rgProducer(rel, scopePath string, target searchTarget, hidden, excludeDotGit bool) string {
	rg := `rg ${rg_cfg:+"$rg_cfg"} --color=never --null -n -H`
	if !q.regex {
		rg += " -F"
	}
	if q.ignoreCase {
		rg += " -i"
	}
	options := `${rg_req:+"$rg_req"}`
	if hidden {
		options += " --hidden"
	}
	for _, glob := range q.globs {
		options += " -g " + pytext.ShellQuote(glob)
	}
	if excludeDotGit {
		options += " -g '!.git/'"
	}
	scope := pytext.ShellQuote(scopePath)
	switch {
	case !target.isAbsolute && dirScopeExcluded(rel, target.isFile, q.globs):
		return "false"
	case !target.isFile:
		return rg + " " + options + " -- " + q.needle() + " " + scope
	}
	// rg applies neither ignore files nor globs to a file named on the command line. So first list the
	// directory of the file with them, one level deep, and look whether the file is still there.
	return `( chk=$( { rg ${rg_cfg:+"$rg_cfg"} ` + options + ` --max-depth 1 --files -0 ` + pytext.ShellQuote(parentScope(scopePath)) + `; ` +
		`printf '\0__RC__=%s\0' "$?"; } | ` +
		`GHOSTHAND_SCOPE=` + scope + ` awk ` + awkScript("search_single_file.awk") + ` ); ` +
		`case "$chk" in ` +
		`"1 0") ` + rg + ` -- ` + q.needle() + ` ` + scope + ` ;; ` +
		`"0 0"|"0 1") exit 1 ;; ` +
		`"0 "*) exit "${chk#0 }" ;; ` +
		`"1 "*) exit "${chk#1 }" ;; ` +
		`*) exit 2 ;; esac )`
}

// parentScope returns the directory of a path that starts with "./", in the same form.
func parentScope(scopePath string) string { return scopePath[:strings.LastIndexByte(scopePath, '/')] }

func (q searchQuery) gitProducer(rel string, isFile, hidden bool) string {
	return `git grep --no-index --exclude-standard --no-color ${git_nocol:+"$git_nocol"} ` +
		`--null -n ` + q.grepFlags() + ` -I -e ` + q.needle() + ` -- ` +
		pytext.ShellJoin(gitGrepPathspecs(rel, isFile, hidden, q.globs))
}

// countBytesWithoutNUL sets gh_n2 to the size of $f without NUL bytes, and gh_t and gh_w to the exit
// status of the tools. Comparing the size tells binary files if grep cannot.
const countBytesWithoutNUL = `brc=$( ( { LC_ALL=C tr -d '\000' < "$f" 2>/dev/null; echo "T$?" >&7; } | ` +
	`{ n2=$(LC_ALL=C wc -c 2>/dev/null); wrc=$?; set -- $n2; echo "W$wrc" >&7; echo "N$1" >&7; } ) 7>&1 ); ` +
	`gh_t=""; gh_w=""; gh_n2=""; ` +
	`for gh_tok in $brc; do case "$gh_tok" in T*) gh_t=${gh_tok#T};; W*) gh_w=${gh_tok#W};; N*) gh_n2=${gh_tok#N};; esac; done; `

// grepCommand is the last resort for minimal systems. Plain grep knows no ignore files and no globs, and
// BusyBox versions differ in what they support, so the script checks that first.
func (q searchQuery) grepCommand(scopePath string, isFile, hidden, excludeDotGit bool) string {
	if isFile {
		return embedassets.MustScript("probe_grep_caps.sh") + q.grepFile(scopePath)
	}
	prune := ""
	if !hidden {
		prune = "-path '*/.*' -prune -o "
	} else if excludeDotGit {
		prune = "-path '*/.git' -prune -o "
	}
	find := "find " + pytext.ShellQuote(scopePath) + " " + prune + "-type f -exec /bin/sh -c "
	return embedassets.MustScript("probe_grep_caps.sh") +
		`if [ "$gh_gbin" -eq 1 ] && [ "$gh_gz" -eq 1 ] && [ "$gh_awknul" -eq 1 ]; then ` +
		q.wrapWindow(q.grepBatches(find)) + `; ` +
		`else ` + q.grepEachFile(find) + `; fi`
}

// grepFile searches one file and never needs a NUL in the output.
func (q searchQuery) grepFile(scopePath string) string {
	return `( f=` + pytext.ShellQuote(scopePath) + `; ` +
		`if [ "$gh_gbin" -eq 0 ] && [ -r "$f" ]; then ` +
		`[ "$gh_binchk" -eq 1 ] || exit 2; ` +
		`n1=$(LC_ALL=C wc -c < "$f" 2>/dev/null) || exit 2; ` +
		`case "$n1" in *[0-9]*) ;; *) exit 2;; esac; ` +
		countBytesWithoutNUL +
		`[ "$gh_t" = "0" ] && [ "$gh_w" = "0" ] || exit 2; ` +
		`case "$gh_n2" in *[0-9]*) ;; *) exit 2;; esac; ` +
		`[ $((n1 + 0)) -eq $((gh_n2 + 0)) ] || exit 1; ` +
		`fi; ` +
		`exec 5>&1; ` +
		`rc=$( ( { grep -n ${gh_gi:+"$gh_gi"} ` + q.grepFlags() + ` -e ` + q.needle() + ` -- "$f"; echo "P$?" >&6; } | ` +
		`{ GH_F="$f" GH_SEP=` + pytext.ShellQuote(q.frameSep) + ` ` + q.awkEnv() + `awk ` + awkScript("search_grep_window.awk") + ` >&5; ` +
		`arc=$?; [ "$arc" -eq 0 ] || echo "A$arc" >&6; } ) 6>&1 ); ` +
		`gh_p=""; gh_a=""; ` +
		`for gh_tok in $rc; do case "$gh_tok" in A*) gh_a=${gh_tok#A};; P*) gh_p=${gh_tok#P};; esac; done; ` +
		`if [ -n "$gh_a" ]; then exit "$gh_a"; fi; ` +
		`exit "${gh_p:-2}" )`
}

// grepBatches passes many files to one grep. It needs a grep that recognizes binary files and separates
// the file name with a NUL.
func (q searchQuery) grepBatches(find string) string {
	batch := `grep -Z -n -H -I ` + q.grepFlags() + ` -e "$GH_PAT" -- "$@" >&5; ` +
		`case $? in 0) echo M;; 1) ;; *) exit 1;; esac`
	return `( GH_PAT=` + q.needle() + `; export GH_PAT; exec 5>&1; ` +
		`gh_sig=$( ` + find + pytext.ShellQuote(batch) + ` sh {} + 3>&- 4>&-; ` +
		`[ $? -eq 0 ] || echo E ); ` +
		`case "$gh_sig" in *E*) exit 2;; *M*) exit 0;; *) exit 1;; esac )`
}

// grepEachFile works with any POSIX grep and awk.
func (q searchQuery) grepEachFile(find string) string {
	batch := `gh_m=0; gh_e=0; ` +
		`for f in "$@"; do ` +
		`if [ "$GH_GBIN" -eq 0 ] && [ -r "$f" ]; then ` +
		`if [ "$GH_BINCHK" -eq 0 ]; then gh_e=1; continue; fi; ` +
		`n1=$(LC_ALL=C wc -c < "$f" 2>/dev/null) || { gh_e=1; continue; }; ` +
		`case "$n1" in *[0-9]*) ;; *) gh_e=1; continue;; esac; ` +
		countBytesWithoutNUL +
		`if [ "$gh_t" = "0" ] && [ "$gh_w" = "0" ]; then ` +
		`case "$gh_n2" in *[0-9]*) ;; *) gh_e=1; continue;; esac; ` +
		`else gh_e=1; continue; fi; ` +
		`[ $((n1 + 0)) -eq $((gh_n2 + 0)) ] || continue; ` +
		`fi; ` +
		`rc=$( ( { grep -n ${GH_GI:+"$GH_GI"} ` + q.grepFlags() + ` -e "$GH_PAT" -- "$f"; echo "P$?" >&6; } | ` +
		`{ GH_F="$f" awk ` + awkScript("search_grep_window.awk") + ` >&5; ` +
		`arc=$?; [ "$arc" -eq 0 ] || echo "A$arc" >&6; } ) 6>&1 ); ` +
		`gh_p=""; gh_a=""; ` +
		`for gh_tok in $rc; do case "$gh_tok" in A*) gh_a=${gh_tok#A};; P*) gh_p=${gh_tok#P};; esac; done; ` +
		`if [ -n "$gh_a" ]; then gh_e=1; ` +
		`else case "$gh_p" in 0) gh_m=1;; 1) ;; *) gh_e=1;; esac; fi; ` +
		`done; ` +
		`[ "$gh_m" -eq 1 ] && echo M; exit "$gh_e"`
	ignoreCase := "0"
	if q.foldsLiteral() {
		ignoreCase = "1"
	}
	return `( GH_PAT=` + q.needle() + `; GH_GBIN=$gh_gbin; GH_BINCHK=$gh_binchk; GH_GI=$gh_gi; ` +
		`GH_SEP=` + pytext.ShellQuote(q.frameSep) + `; GHOSTHAND_PATTERN=` + q.windowPattern() + `; GHOSTHAND_ICASE=` + ignoreCase + `; ` +
		`export GH_PAT GH_GBIN GH_BINCHK GH_GI GH_SEP GHOSTHAND_PATTERN GHOSTHAND_ICASE; ` +
		`exec 5>&1; ` +
		`gh_sig=$( ` + find + pytext.ShellQuote(batch) + ` sh {} +; ` +
		`[ $? -eq 0 ] || echo E ); ` +
		`case "$gh_sig" in *E*) exit 2;; *M*) exit 0;; *) exit 1;; esac )`
}
