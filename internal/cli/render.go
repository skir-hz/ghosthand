package cli

import (
	"fmt"
	"strings"

	"github.com/skir-hz/ghosthand/internal/ipc"
	"github.com/skir-hz/ghosthand/internal/ops"
	"github.com/skir-hz/ghosthand/internal/pytext"
	"github.com/skir-hz/ghosthand/internal/version"
)

func (a *app) renderInfo(r result) {
	optional := func(name string) string {
		if !truthy(r[name]) {
			return ""
		}
		return " " + name + "=" + sanitize(r.str(name))
	}
	configured := ""
	if r.str("configured_root") != r.str("root") {
		configured = optional("configured_root")
	}
	yesNo := func(value bool, yes, no string) string {
		if value {
			return yes
		}
		return no
	}
	exists := yesNo(r["root_exists"] == false, ",exists=no", "")
	a.printf("target=%s transport=%s%s%s root=%s%s (writable=%s%s) sudo=%s\n",
		r.orDash("target"), r.orDash("transport"), optional("wsl_distro"), optional("mode"), r.orDash("root"), configured,
		yesNo(truthy(r["root_writable"]), "yes", "no"), exists, yesNo(truthy(r["sudo_enabled"]), "on", "off"))
	a.printf("host=%s user=%s(uid=%s) os=%s shell=%s\n",
		r.orDash("hostname"), r.orDash("user"), dashIfNull(r["uid"]), r.orDash("os"), r.orDash("shell"))
	roots := func(name string) string {
		var items []string
		for _, item := range r.list(name) {
			items = append(items, sanitize(text(item)))
		}
		if items == nil {
			return ""
		}
		return " " + name + "=" + strings.Join(items, ",")
	}
	tools := asResult(r["tools"])
	var available []string
	for _, name := range []string{"rg", "git", "grep", "python3", "sudo"} {
		available = append(available, name+":"+yesNo(truthy(tools[name]), "y", "n"))
	}
	a.printf("policy=%s%s%s output_limit=%s tools=%s\n",
		yesNo(truthy(r["restrict_to_root"]), "restricted", "unrestricted"), roots("readonly_roots"), roots("writable_roots"),
		r.str("output_limit"), strings.Join(available, ","))
	if hint, _ := r["hint"].(string); hint != "" {
		a.printf("hint: %s\n", sanitize(hint))
	}
}

func (a *app) renderList(r result, maxEntries int64) {
	for _, item := range r.list("entries") {
		entry := asResult(item)
		size, suffix := dashIfNull(entry["size"]), ""
		if entry["type"] == "directory" {
			size, suffix = "-", "/"
		}
		a.printf("%-9s %10s  %s%s\n", entry.str("type"), size, entry.str("path"), suffix)
	}
	if truthy(r["truncated"]) {
		a.printf("[truncated at %d entries; raise --max-entries]\n", maxEntries)
	}
	if truthy(r["skipped_entries"]) {
		a.printf("[skipped_entries=%s]\n", r.str("skipped_entries"))
	}
}

func (a *app) renderStat(r result) {
	parts := []string{
		"path=" + sanitize(r.str("path")),
		"type=" + sanitize(r.str("type")),
		"size=" + dashIfNull(r["size"]),
		"mode=" + dashIfNull(r["mode"]),
		"uid=" + formatOwner(r["uid"], r["user"]),
		"gid=" + formatOwner(r["gid"], r["group"]),
		"mtime=" + formatMTime(r["mtime"]),
	}
	for _, name := range []string{"sha256", "symlink_target", "target_type"} {
		if r[name] != nil {
			parts = append(parts, name+"="+sanitize(r.str(name)))
		}
	}
	a.printf("%s\n", strings.Join(parts, " "))
}

// searchOK follows the rg/grep convention: 0 means matches, 1 means none, anything else is a failure.
func searchOK(r result) bool {
	code, ok := intOf(r["exit_code"])
	return ok && (code == 0 || code == 1)
}

func (a *app) renderSearch(r result, maxResults int64) {
	matches := r.list("matches")
	for _, item := range matches {
		match := asResult(item)
		a.printf("%s:%s:%s\n", match.str("path"), match.str("line"), match.str("text"))
	}
	switch truncated := truthy(r["truncated"]); {
	case truncated && truthy(r["output_truncated"]) && int64(len(matches)) < maxResults:
		a.printf("[truncated at output limit; narrow sub_path or pattern]\n")
	case truncated:
		a.printf("[truncated at %d matches; raise --max-results]\n", maxResults)
	case len(matches) == 0 && searchOK(r):
		a.printf("(no matches)\n")
	}
	if searchOK(r) {
		return
	}
	switch stderr, _ := r["stderr"].(string); {
	case stderr != "":
		a.eprintf("%s", withNewline(stderr))
	case truthy(r["timed_out"]):
		a.eprintf("ERROR [TIMEOUT]: Search timed out after %sms (process_state=%s)\n", r.str("duration_ms"), r.str("process_state"))
	default:
		a.eprintf("ERROR [SEARCH_FAILED]: Search exited with code %s\n", r.str("exit_code"))
	}
}

// lineRange carries the request options that shape line-range read output.
type lineRange struct {
	start       int64
	end         *int64
	lineNumbers bool
	batch       bool // The options apply to several files.
}

// charBudget describes the character limit the daemon applied to a read.
type charBudget struct{ maxChars, clampedFrom, hardCap any }

func budgetOf(r result) charBudget {
	return charBudget{r["max_chars"], r["max_chars_clamped_from"], r["max_chars_cap"]}
}

func (b charBudget) canRaise() bool { return canRaise(b.maxChars, b.clampedFrom, b.hardCap) }

func (b charBudget) suffix() string {
	if b.clampedFrom == nil {
		return ""
	}
	return fmt.Sprintf(" max_chars=%s(clamped_from=%s)", text(b.maxChars), text(b.clampedFrom))
}

func eolSuffix(r result) string {
	if eol := r["eol"]; eol == "crlf" || eol == "mixed" {
		return " eol=" + r.str("eol")
	}
	return ""
}

// shownLines returns the first and last displayed line; last is nil when nothing is shown.
func shownLines(r result, requested lineRange) (first int64, last *int64, label string) {
	first = requested.start
	if start, ok := intOf(r["start_line"]); ok {
		first = start
	}
	total := r.count("total_lines")
	if first > total {
		return first, nil, "empty"
	}
	if r.has("end_line") {
		if end, ok := intOf(r["end_line"]); ok {
			last = &end
		}
	} else {
		end := first + 199
		if requested.end != nil {
			end = *requested.end
		}
		end = min(end, total)
		last = &end
	}
	label = "empty"
	if last != nil {
		label = fmt.Sprintf("%d-%d", first, *last)
	}
	if truthy(r["content_truncated"]) {
		label += " (truncated)"
	}
	return first, last, label
}

func (a *app) renderRange(r result, requested lineRange, budget charBudget, showClamp bool) {
	first, last, label := shownLines(r, requested)
	exhausted, clamp := "", ""
	if truthy(r["budget_exhausted"]) {
		exhausted = " budget_exhausted=true"
	}
	if showClamp {
		clamp = budget.suffix()
	}
	a.printf("# path=%s lines=%s total_lines=%s sha256=%s%s%s%s\n",
		r.str("path"), label, r.str("total_lines"), r.str("sha256"), eolSuffix(r), exhausted, clamp)
	content, _ := r["content"].(string)
	if requested.lineNumbers {
		a.writeText(numberLines(content, first))
	} else {
		a.writeText(content)
	}
	total := r.count("total_lines")
	switch {
	case truthy(r["content_truncated"]):
		a.printf("[%s]\n", a.truncationHint(r, content, first, last, budget.canRaise()))
	case requested.end == nil && last != nil && *last < total:
		a.printf("[%s]\n", a.windowHint(r, requested.batch, *last+1, total))
	}
}

// windowHint tells the reader that the default line window, not the character limit, ended the content.
func (a *app) windowHint(r result, batch bool, next, total int64) string {
	if batch {
		return fmt.Sprintf("default 200-line window; widen the batch with --end-line %d or %s--start-line %d", total, a.readIndividually(r), next)
	}
	return fmt.Sprintf("default 200-line window; widen with --end-line %d or continue with --start-line %d", total, next)
}

// readIndividually starts a suggestion to read one file of a batch on its own; line options follow it.
func (a *app) readIndividually(r result) string {
	requested := r.str("path")
	if truthy(r["requested_path"]) {
		requested = r.str("requested_path")
	}
	if strings.HasPrefix(requested, "-") {
		requested = "./" + requested // The command would take it for an option.
	}
	individually := "read individually with "
	if hints := a.hints(); hints.ok {
		if quoted, ok := quoteArg(requested); ok {
			individually += "ghosthand" + hints.prefix + " read " + quoted + " "
		}
	}
	return individually
}

func numberLines(content string, first int64) string {
	var lines []string
	for len(content) > 0 {
		end := strings.IndexAny(content, "\r\n") + 1
		if end == 0 {
			end = len(content)
		} else if strings.HasPrefix(content[end-1:], "\r\n") {
			end++
		}
		lines = append(lines, content[:end])
		content = content[end:]
	}
	width := len(fmt.Sprint(first + int64(len(lines)) - 1))
	var b strings.Builder
	for i, line := range lines {
		fmt.Fprintf(&b, "%*d | %s", width, first+int64(i), line)
	}
	return b.String()
}

// truncationHint tells the reader how to get the rest: raise the limit, resume at a line, or slice a
// single line that alone exceeds the limit.
func (a *app) truncationHint(r result, content string, first int64, last *int64, canRaise bool) string {
	hints := a.hints()
	batch := truthy(r["budget_exhausted"])
	var resume int64
	if last != nil {
		resume = *last
		if strings.HasSuffix(content, "\n") || strings.HasSuffix(content, "\r") {
			resume++
		}
	}
	oversizedLine := last != nil && resume == first

	if !batch {
		raise := ""
		if canRaise {
			raise = "raise --max-chars, "
		}
		switch {
		case last == nil && canRaise:
			return "content truncated at output limit; raise --max-chars or read a narrower line range"
		case last == nil:
			return "content truncated at output limit; read a narrower line range"
		case oversizedLine:
			comma := ""
			if canRaise {
				comma = ","
			}
			return fmt.Sprintf("content truncated at output limit; line %d exceeds output limit; %sskip with --start-line %d%s or slice with %s",
				*last, raise, *last+1, comma, hints.execCommand())
		case canRaise:
			return fmt.Sprintf("content truncated at output limit; raise --max-chars, continue with --start-line %d, or read a narrower range", resume)
		}
		return fmt.Sprintf("content truncated at output limit; continue with --start-line %d or read a narrower range", resume)
	}

	individually := a.readIndividually(r)
	switch {
	case last == nil:
		return fmt.Sprintf("content skipped: batch character budget exhausted; %s--start-line %d", individually, first)
	case oversizedLine && !canRaise:
		return fmt.Sprintf("content truncated at batch character budget; line %d exceeds character budget; skip with --start-line %d or slice with %s",
			*last, *last+1, hints.execCommand())
	case canRaise:
		individually = "raise --max-chars or " + individually
	}
	return fmt.Sprintf("content truncated at batch character budget; %s--start-line %d", individually, resume)
}

func (a *app) renderBatchRead(r result, requested lineRange) {
	budget := budgetOf(r)
	for i, value := range r.list("files") {
		item := asResult(value)
		if i > 0 {
			a.printf("\n")
		}
		if truthy(item["ok"]) {
			a.renderRange(item, requested, budget, i == 0)
			continue
		}
		clamp := ""
		if i == 0 {
			clamp = budget.suffix()
		}
		a.printf("# path=%s error=%s message=%s%s\n", item.str("path"), item.str("error_code"), item.str("message"), clamp)
	}
}

func (a *app) renderTail(r result) {
	budget, truncated := budgetOf(r), ""
	if truthy(r["content_truncated"]) {
		truncated = " truncated=true"
	}
	a.printf("# path=%s mode=tail lines=%s byte_offset=%s/%s sha256=none%s%s%s\n",
		r.str("path"), r.str("lines_returned"), r.str("byte_offset"), r.str("file_size"), eolSuffix(r), truncated, budget.suffix())
	content, _ := r["content"].(string)
	a.writeText(content)
	if truncated == "" {
		return
	}
	advice := "use smaller --tail-lines/--tail-bytes or inspect with "
	if budget.canRaise() {
		advice = "raise --max-chars, use smaller --tail-lines/--tail-bytes, or inspect with "
	}
	a.printf("[tail content truncated (output limit or 4 MiB scan cap reached); showing newest content; %s%s]\n",
		advice, a.hints().execCommand())
}

func (a *app) renderUpdate(r result) {
	a.printf("ok path=%s bytes_written=%s sha256=%s atomic_method=%s\n",
		r.str("path"), r.str("bytes_written"), r.str("sha256"), r.str("atomic_method"))
}

func (a *app) renderSync(r result) {
	prefix := "ok"
	if truthy(r["dry_run"]) {
		prefix = "dry-run"
	}
	var changes []string
	for _, group := range []struct{ name, sign, suffix string }{
		{"created", "+", ""}, {"updated", "~", ""}, {"deleted", "-", ""}, {"deleted_dirs", "-", "/"},
	} {
		for _, path := range r.list(group.name) {
			changes = append(changes, group.sign+" "+sanitize(text(path))+group.suffix)
		}
	}
	optional := ""
	if dirs := r.list("deleted_dirs"); len(dirs) > 0 {
		optional = fmt.Sprintf(" deleted_dirs=%d", len(dirs))
	}
	skipped := ""
	if truthy(r["skipped_symlinks"]) {
		skipped = " skipped_symlinks=" + r.str("skipped_symlinks")
	}
	a.printf("%s path=%s created=%d updated=%d deleted=%d%s unchanged=%d%s bytes=%s duration=%s\n",
		prefix, sanitize(r.str("path")), len(r.list("created")), len(r.list("updated")), len(r.list("deleted")), optional,
		r.count("unchanged_count"), skipped, formatBytes(r["bytes_transferred"]), formatDuration(r["duration_ms"]))
	const limit = 20
	for i, line := range changes {
		if i == limit {
			a.printf("[... %d more changes]\n", len(changes)-limit)
			break
		}
		a.printf("%s\n", line)
	}
}

// truncationNotes describes shortened exec output and how to page through the rest.
func (a *app) truncationNotes(r result) []string {
	var notes, hintParts []string
	for _, stream := range []string{"stdout", "stderr"} {
		if truthy(r[stream+"_truncated"]) {
			notes = append(notes, stream+"_truncated=true")
		}
	}
	if len(notes) > 0 && r["output_limit_clamped_from"] != nil {
		notes = append(notes, fmt.Sprintf("output_limit=%s (clamped from %s)", r.str("output_limit"), r.str("output_limit_clamped_from")))
	}
	if !truthy(r["output_id"]) {
		return notes
	}
	id := r.str("output_id")
	hints := a.hints()
	command, same := "ghosthand"+hints.prefix+" output "+id, ""
	if !hints.ok {
		command, same = "output "+id, " (with same "+hints.flag+")"
	}
	for _, stream := range []string{"stdout", "stderr"} {
		if !truthy(r[stream+"_truncated"]) {
			continue
		}
		streamFlag, label := "", ""
		if stream == "stderr" {
			streamFlag, label = " --stream stderr", "stderr "
		}
		omitted, omittedEnd := r[stream+"_omitted_offset"], r[stream+"_omitted_end"]
		cached, total := r[stream+"_cached_chars"], r[stream+"_total_chars"]
		if omitted == nil {
			hintParts = append(hintParts, "read all: "+command+streamFlag+same)
			continue
		}
		var parts []string
		if cached != nil && total != nil {
			parts = append(parts, fmt.Sprintf("%scached=%s/%s", label, text(cached), text(total)))
			label = ""
		}
		if omittedEnd != nil {
			parts = append(parts, fmt.Sprintf("%somitted=%s..%s", label, text(omitted), text(omittedEnd)),
				"read omitted: "+command+streamFlag+" --omitted-only"+same)
			// Only what is cached can be read, so the suggested length is never clamped.
			start, _ := intOf(omitted)
			end, _ := intOf(omittedEnd)
			if cachedChars, ok := intOf(cached); ok {
				end = min(end, cachedChars)
			}
			if readable := end - start; readable > ops.OutputPageChars {
				parts = append(parts, fmt.Sprintf("one page: add --length %d", readable))
			}
		} else {
			parts = append(parts, "read omitted: "+command+streamFlag+" --offset "+text(omitted)+same)
		}
		hintParts = append(hintParts, strings.Join(parts, "; "))
	}
	if len(hintParts) == 0 {
		hintParts = append(hintParts, "read all: "+command+" [--stream stderr]"+same)
	}
	return append(notes, "output_id="+id+" ("+strings.Join(hintParts, "; ")+")")
}

func (a *app) renderExec(r result) {
	truncation := a.truncationNotes(r)
	if len(truncation) > 0 {
		a.printf("[truncated %s]\n", strings.Join(truncation, " "))
	}
	stdout, _ := r["stdout"].(string)
	a.printf("%s", stdout)
	if stderr, _ := r["stderr"].(string); stderr != "" {
		a.eprintf("%s", withNewline(stderr))
	}
	if len(truncation) == 0 && r["output_limit_clamped_from"] != nil {
		a.eprintf("[ghosthand] note: --max-output-chars %s clamped to %s\n", r.str("output_limit_clamped_from"), r.str("output_limit"))
	}
	var notes []string
	if truthy(r["timed_out"]) {
		notes = append(notes, "timed_out=true")
	}
	if r.has("error_code") {
		notes = append(notes, "error_code="+r.str("error_code"))
	}
	notes = append(notes, truncation...)
	if code, ok := intOf(r["exit_code"]); ok && code == 0 && len(notes) == 0 {
		return
	}
	if stdout != "" && !strings.HasSuffix(stdout, "\n") {
		a.printf("\n")
	}
	suffix := ""
	for _, note := range notes {
		suffix += " " + note
	}
	a.printf("[exit_code=%s process_state=%s duration_ms=%s%s]\n",
		r.str("exit_code"), r.str("process_state"), r.str("duration_ms"), suffix)
}

// remoteExit passes the remote status through; timeouts, unknown states, and structured errors are 1.
func remoteExit(r result) int {
	code, ok := intOf(r["exit_code"])
	switch {
	case ok && code > 0 && code <= 255:
		return int(code)
	case ok && code == 0 && !r.has("error_code"):
		return exitOK
	}
	return exitFailure
}

func (a *app) renderOutput(r result, omittedOnly bool) {
	next := "eof"
	if r["next_offset"] != nil {
		next = r.str("next_offset")
	}
	meta := fmt.Sprintf("stream=%s offset=%s next_offset=%s cached_chars=%s total_chars=%s",
		r.str("stream"), r.str("offset"), next, r.str("cached_chars"), r.str("total_chars"))
	if r.has("omitted_start") && r.has("omitted_end") {
		meta += fmt.Sprintf(" omitted=%s..%s", r.str("omitted_start"), r.str("omitted_end"))
	}
	if omittedOnly || truthy(r["omitted_only"]) {
		meta += " omitted_only=true"
	}
	if r.count("cached_chars") < r.count("total_chars") {
		meta += " capture_truncated=true"
	}
	meta += pageLimitSuffix(r)
	a.renderPage(meta, r)
}

func pageLimitSuffix(r result) string {
	if r["length_clamped_from"] == nil {
		return ""
	}
	return fmt.Sprintf(" page_limit=%s(clamped_from=%s)", r.str("page_limit"), r.str("length_clamped_from"))
}

// renderPage repeats the paging metadata below the content, where it is visible after long output.
func (a *app) renderPage(meta string, r result) {
	content, _ := r["content"].(string)
	a.printf("# %s\n", meta)
	a.writeText(content)
	a.printf("[%s]\n", meta)
}

func (a *app) renderJobStart(r result) {
	a.printf("job_id=%s state=%s cwd=%s\n", r.str("job_id"), r.str("state"), r.str("cwd"))
	if hints := a.hints(); hints.ok {
		a.printf("[poll: ghosthand%s job status %s --tail-lines 50]\n", hints.prefix, r.str("job_id"))
	} else {
		a.printf("[poll: job status %s --tail-lines 50 (with same %s)]\n", r.str("job_id"), hints.flag)
	}
}

func (a *app) renderJobStatus(r result) {
	truncated := ""
	if truthy(r["log_truncated"]) {
		truncated = " log_truncated=true"
	}
	a.renderPage(fmt.Sprintf("job_id=%s state=%s exit_code=%s next_offset=%s available_chars=%s%s%s",
		r.str("job_id"), r.str("state"), dashIfNull(r["exit_code"]), r.str("next_offset"), r.str("available_chars"),
		truncated, pageLimitSuffix(r)), r)
}

func (a *app) renderJobList(r result) {
	jobs := r.list("jobs")
	if len(jobs) == 0 {
		a.printf("(no jobs)\n")
		return
	}
	at := now()
	for _, value := range jobs {
		job := asResult(value)
		preview := "-"
		if command, ok := job["command"].(string); ok {
			preview = strings.Join(strings.FieldsFunc(command, pytext.IsSpace), " ")
			if runes := []rune(preview); len(runes) > 80 {
				preview = string(runes[:77]) + "..."
			}
		}
		a.printf("%s  %-7s  exit=%-4s  %8s  %8s  %8s  %s\n", job.str("job_id"), job.str("state"), dashIfNull(job["exit_code"]),
			formatDuration(job["duration_ms"]), formatBytes(job["log_size"]), formatAge(job["created_at"], at), preview)
	}
	if truthy(r["truncated"]) {
		total := fmt.Sprint(len(jobs))
		if r.has("total_jobs") {
			total = r.str("total_jobs")
		}
		a.printf("[truncated at %d of %s jobs; raise --max-results]\n", len(jobs), total)
	}
}

const staleDaemonWarning = "WARNING: running daemon version/commit differs from installed code; run 'ghosthand daemon stop'\n"

// daemonMismatch reports whether the daemon was started from other code than this executable.
func daemonMismatch(status result) bool {
	commit := version.ResolvedCommit()
	daemonCommit, ok := status["git_commit"].(string)
	if !ok {
		daemonCommit = "unknown"
	}
	state := ipc.ReadState()
	return status["version"] != version.Version || daemonCommit != commit || (state != nil && state.IsOtherBuild())
}

func (a *app) renderDaemonStatus(r result) {
	idle, versionPart := "", ""
	if r.has("idle_seconds") {
		idle = " idle=" + r.str("idle_seconds") + "s"
	}
	if truthy(r["version"]) {
		versionPart = " version=" + r.str("version")
	}
	a.printf("running pid=%s port=%s uptime=%ss%s idle_timeout=%ss config=%s%s\n", r.str("pid"), r.str("port"),
		r.str("uptime_seconds"), idle, r.str("idle_timeout_seconds"), r.str("config_path"), versionPart)
	if truthy(r["config_error"]) {
		a.printf("WARNING: config_error=%s\n", r.str("config_error"))
	}
	for _, value := range r.list("sessions") {
		session := asResult(value)
		env, sudo, connection := "", "off", ""
		if truthy(session["env_file"]) {
			env = "  env_file=" + session.str("env_file")
		}
		if truthy(session["sudo_enabled"]) {
			sudo = "on"
		}
		if session.has("connected") {
			connection = "  idle"
			if truthy(session["connected"]) {
				connection = "  connected"
			}
		}
		a.printf("  %s%s  target=%s  sudo=%s%s\n", session.str("project_dir"), env, session.str("target"), sudo, connection)
	}
	if daemonMismatch(r) {
		a.printf(staleDaemonWarning)
	}
}
