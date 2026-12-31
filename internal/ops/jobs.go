package ops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/embedassets"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/pytext"
)

const (
	jobHelperTimeout = 15 * time.Second
	// jobQueryTimeout is for status and list. On a busy target, starting the helper alone can take longer
	// than jobHelperTimeout, and waiting longer for an operation that only reads does no harm.
	jobQueryTimeout = 30 * time.Second
	// jobQueryRecovery must not claim that a job is alive: a query that timed out tells nothing about it.
	jobQueryRecovery = "The target did not respond in time, possibly because it is under heavy load. This does not mean that a job failed: " +
		"jobs run independently of this query, which is read-only and can safely be retried later."
	// jobLogLimit is how much of a job log is available, in bytes. linux_job.py stores one byte more, which
	// tells that the output was longer.
	jobLogLimit      = 256 * 1024
	maxJobLogs       = 8
	maxJobResults    = 500
	minCommandBudget = 256
)

// Job states. JobStateLost means that nobody watches the job anymore, so its result is unknown.
const (
	jobStateRunning = "running"
	jobStateLost    = "lost"
)

// JobState is what the target knows about a job.
type JobState struct {
	State      string `json:"state"` // "running", "exited", "killed", or "lost".
	ExitCode   *int   `json:"exit_code"`
	DurationMS *int64 `json:"duration_ms"`
}

// JobResult describes a job that was started or killed.
type JobResult struct {
	RequestID string `json:"request_id"`
	Target    string `json:"target"`
	CWD       string `json:"cwd,omitempty"` // Only after a start.
	JobID     string `json:"job_id"`
	JobState
}

// JobStatusRequest selects a part of a job log: a page, or its last lines.
type JobStatusRequest struct {
	JobID     string
	Offset    int
	Length    *int
	TailLines *int // Cannot be combined with Offset or Length.
}

// JobStatusResult is the state of a job with a part of its redacted log. All positions count characters.
type JobStatusResult struct {
	JobResult
	Content           string `json:"content"`
	Offset            int    `json:"offset"`
	NextOffset        int    `json:"next_offset"` // Where to continue, even at the end of the log.
	AvailableChars    int    `json:"available_chars"`
	LogTruncated      bool   `json:"log_truncated"`
	PageLimit         int    `json:"page_limit,omitempty"` // Not set for the last lines.
	LengthClampedFrom *int   `json:"length_clamped_from,omitempty"`
}

// JobInfo is an entry in the list of jobs. Values that the target does not know are nil.
type JobInfo struct {
	JobID string `json:"job_id"`
	JobState
	LogSize    int64    `json:"log_size"`
	CreatedAt  float64  `json:"created_at"` // Seconds since the Unix epoch, like FinishedAt.
	FinishedAt *float64 `json:"finished_at"`
	CWD        *string  `json:"cwd"`
	Command    *string  `json:"command"` // Redacted, and possibly cut off.
}

// JobListResult lists jobs, running ones first and then the latest ones.
type JobListResult struct {
	RequestID string    `json:"request_id"`
	Target    string    `json:"target"`
	CWD       string    `json:"cwd"`
	Jobs      []JobInfo `json:"jobs"`
	Truncated bool      `json:"truncated"`
	TotalJobs int       `json:"total_jobs"`
}

// JobPruneRequest selects finished jobs to forget. Without any condition, the latest 20 are kept.
type JobPruneRequest struct {
	Keep          *int
	OlderThanDays *float64
	All           bool // Cannot be combined with the others.
}

// JobPruneResult tells which jobs were deleted.
type JobPruneResult struct {
	RequestID    string   `json:"request_id"`
	Target       string   `json:"target"`
	CWD          string   `json:"cwd"`
	PrunedJobIDs []string `json:"pruned_job_ids"`
	PrunedCount  int      `json:"pruned_count"`
	KeptCount    int      `json:"kept_count"`
	RunningCount int      `json:"running_count"`
	FreedBytes   int64    `json:"freed_bytes"`
}

// JobStart starts a command that keeps running without a connection. It is never started twice, not even
// if the connection is lost; the error has the job ID then.
func (p *Project) JobStart(ctx context.Context, command, cwd string) (result *JobResult, err error) {
	env := p.newSubject("cwd", cwd)
	defer p.explain(env, &err)
	if pytext.Strip(command) == "" || strings.ContainsRune(command, 0) {
		return nil, invalidArgument("Provide a nonempty shell command")
	}
	parsed, err := parseWritePath(cwd, p.settings)
	if err != nil {
		return nil, err
	}
	if err := p.settings.CheckCommand(command); err != nil {
		return nil, err
	}
	jobID := randomHex(16)
	env.ids["job_id"] = jobID
	err = p.once(ctx, env, func(s backend.Session) error {
		dir, writable, err := enterCWD(ctx, s, parsed, p.settings, func(cwd string) { env.ids["cwd"] = cwd })
		if err != nil {
			return err
		}
		restrict := p.settings.EffectiveRestrictToRoot()
		request := map[string]any{
			"action": "start", "job_id": jobID, "root": s.Root(), "command": command, "cwd": dir, "restrict_to_root": restrict,
		}
		if restrict {
			request["cwd_roots"] = append([]string{s.Root()}, writable...)
		}
		var state JobState
		if err := runJobHelper(ctx, s.Conn(), jobHelperTimeout, request, &state); err != nil {
			return err
		}
		result = &JobResult{env.requestID, env.target, dir, jobID, state}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// JobKill ends a job with all of its processes. If the job does not end in time, it is still running.
func (p *Project) JobKill(ctx context.Context, jobID string) (result *JobResult, err error) {
	env := p.newSubject("job_id", jobID)
	defer p.explain(env, &err)
	if err := checkJobID(jobID); err != nil {
		return nil, err
	}
	err = p.once(ctx, env, func(s backend.Session) error {
		var state JobState
		if err := runJobHelper(ctx, s.Conn(), jobHelperTimeout, map[string]any{"action": "kill", "job_id": jobID, "root": s.Root()}, &state); err != nil {
			return err
		}
		result = &JobResult{RequestID: env.requestID, Target: env.target, JobID: jobID, JobState: state}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func checkJobID(jobID string) error {
	if !hexIDRE.MatchString(jobID) {
		return invalidArgument("Invalid job_id (expected 32 lowercase hex characters)")
	}
	return nil
}

// JobStatus returns the state of a job and a part of its log. While the job is running, a line only
// becomes available once it is complete.
func (p *Project) JobStatus(ctx context.Context, req JobStatusRequest) (result *JobStatusResult, err error) {
	env := p.newSubject("job_id", req.JobID)
	defer p.explainJobQuery(env, &err)
	if err := checkJobID(req.JobID); err != nil {
		return nil, err
	}
	if req.Offset < 0 || req.TailLines != nil && *req.TailLines < 0 {
		return nil, invalidArgument("Invalid log range")
	}
	if req.TailLines != nil && (req.Offset != 0 || req.Length != nil) {
		return nil, invalidArgument("tail_lines cannot be combined with offset or length")
	}
	pageChars, clampedFrom, err := resolvePageLimit(p.settings.OutputLimit, req.Length)
	if err != nil {
		return nil, err
	}
	err = p.readOnly(ctx, env, func(s backend.Session) error {
		var reply struct {
			JobState
			LogPath string `json:"log_path"`
			LogSize int64  `json:"log_size"`
		}
		if err := runJobHelper(ctx, s.Conn(), jobQueryTimeout, map[string]any{"action": "status", "job_id": req.JobID, "root": s.Root()}, &reply); err != nil {
			return err
		}
		raw, err := p.readJobLog(ctx, s.FS(), reply.LogPath, reply.LogSize)
		if err != nil {
			return err
		}
		content, truncated := decodeJobLog(raw, reply.State)
		out := &JobStatusResult{
			JobResult:      JobResult{RequestID: env.requestID, Target: env.target, JobID: req.JobID, JobState: reply.JobState},
			AvailableChars: utf8.RuneCountInString(content), LogTruncated: truncated,
		}
		if req.TailLines != nil {
			tail, cut := lastLogLines(content, *req.TailLines, min(p.settings.OutputLimit, 2*OutputPageChars))
			out.Content, out.LogTruncated = tail, truncated || cut
			out.Offset, out.NextOffset = out.AvailableChars-utf8.RuneCountInString(tail), out.AvailableChars
			result = out
			return nil
		}
		if req.Offset > out.AvailableChars {
			return invalidArgument("Offset exceeds available log")
		}
		runes := []rune(content)
		end := req.Offset + min(pageChars, len(runes)-req.Offset)
		if end < len(runes) {
			end = alignLogPageEnd(runes, req.Offset, end)
		}
		out.Content, out.Offset, out.NextOffset = string(runes[req.Offset:end]), req.Offset, end
		out.PageLimit, out.LengthClampedFrom = pageChars, clampedFrom
		result = out
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// explainJobQuery is explain for the operations that only read. It must not be used for others, because
// it says that a retry is safe.
func (p *Project) explainJobQuery(env envelope, err *error) {
	p.explain(env, err)
	if public, ok := errs.As(*err); ok && public.ErrorCode == errs.Timeout && !errors.Is(*err, context.Canceled) {
		public.Details["recovery"] = jobQueryRecovery
	}
}

// readJobLog returns the start of a log, up to one byte more than jobLogLimit. Only what is not known from
// an earlier call is transferred, because a log only grows.
func (p *Project) readJobLog(ctx context.Context, fs backend.FileSystem, name string, size int64) ([]byte, error) {
	size = min(size, jobLogLimit+1)
	known := p.jobLogs.get(name)
	missing := size - int64(len(known))
	if missing <= 0 {
		return p.jobLogs.put(name, known), nil
	}
	added, err := withFile(ctx, fs, name, func(file backend.File) ([]byte, error) {
		data := make([]byte, missing)
		n, err := io.ReadFull(io.NewSectionReader(file, int64(len(known)), missing), data)
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			err = nil // The next call gets the rest.
		}
		return data[:n], err
	})
	if err != nil {
		return nil, err
	}
	return p.jobLogs.put(name, slices.Concat(known, added)), nil
}

// decodeJobLog returns the redacted text of a log. truncated tells that the job printed more than what is
// kept.
func decodeJobLog(raw []byte, state string) (content string, truncated bool) {
	truncated = len(raw) > jobLogLimit
	text := decodeLossy(raw[:min(len(raw), jobLogLimit)])
	if (state == jobStateRunning || state == jobStateLost) && !truncated {
		// More may follow. That also goes for a "\r" at the end, which may be half of a "\r\n".
		lineFeed := strings.LastIndexByte(text, '\n')
		carriageReturn := strings.LastIndexByte(text[:max(0, len(text)-1)], '\r')
		text = text[:max(lineFeed, carriageReturn)+1]
	}
	// Redacting a short secret makes the text longer, which must not truncate it.
	output := NewRedactedOutputBuffer(jobLogLimit * 4)
	output.Append(text, true)
	return output.Display(), truncated
}

// lastLogLines returns the last count lines with at most limit characters. cut tells that this is less
// than count lines ask for; a line that is too long on its own is cut at its start.
func lastLogLines(content string, count, limit int) (tail string, cut bool) {
	lines := pytext.SplitLinesKeepEnds(content)
	start, size := len(content), 0
	for i := len(lines) - 1; i >= max(0, len(lines)-count); i-- {
		length := utf8.RuneCountInString(lines[i])
		if size+length > limit {
			if size == 0 {
				return string([]rune(lines[i])[length-limit:]), true
			}
			return content[start:], true
		}
		start -= len(lines[i])
		size += length
	}
	return content[start:], false
}

// alignLogPageEnd moves the end of a page, which must be before the end of content, back to the last "\n"
// or lone "\r" on it. Without any, it still does not separate a "\r\n" if that leaves any text.
func alignLogPageEnd(content []rune, offset, rawEnd int) int {
	for i := rawEnd - 1; i >= offset; i-- {
		if content[i] == '\n' || content[i] == '\r' && content[i+1] != '\n' {
			return i + 1
		}
	}
	if rawEnd-offset > 1 && content[rawEnd-1] == '\r' && content[rawEnd] == '\n' {
		return rawEnd - 1
	}
	return rawEnd
}

// JobList lists the jobs of the project. state is "all", "running", or "finished".
func (p *Project) JobList(ctx context.Context, maxResults int, state string) (result *JobListResult, err error) {
	env := p.newSubject("cwd", ".")
	defer p.explainJobQuery(env, &err)
	if maxResults < 1 || maxResults > maxJobResults || !slices.Contains([]string{"all", "running", "finished"}, state) {
		return nil, invalidArgument("Expected 1 <= max_results <= 500 and state in ('all', 'running', 'finished')")
	}
	err = p.readOnly(ctx, env, func(s backend.Session) error {
		env.ids["cwd"] = s.Root()
		out := &JobListResult{RequestID: env.requestID, Target: env.target, CWD: s.Root()}
		request := map[string]any{"action": "list", "root": s.Root(), "max_results": maxResults, "state": state}
		if err := runJobHelper(ctx, s.Conn(), jobQueryTimeout, request, out); err != nil {
			return err
		}
		out.Jobs = append([]JobInfo{}, out.Jobs...) // An absent list has to be [] in JSON.
		for i := range out.Jobs {
			if command := out.Jobs[i].Command; command != nil {
				redacted := NewRedactedOutputBuffer(max(4*utf8.RuneCountInString(*command), minCommandBudget))
				redacted.Append(*command, true)
				*command = redacted.Display()
			}
		}
		result = out
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// JobPrune deletes the records and logs of finished jobs.
func (p *Project) JobPrune(ctx context.Context, req JobPruneRequest) (result *JobPruneResult, err error) {
	env := p.newSubject("cwd", ".")
	defer p.explain(env, &err)
	if req.All && (req.Keep != nil || req.OlderThanDays != nil) {
		return nil, invalidArgument("prune_all cannot be combined with keep or older_than_days")
	}
	if req.Keep != nil && *req.Keep < 0 {
		return nil, invalidArgument("keep must be >= 0")
	}
	if days := req.OlderThanDays; days != nil && (math.IsNaN(*days) || math.IsInf(*days, 0) || *days < 0) {
		return nil, invalidArgument("older_than_days must be a finite number >= 0")
	}
	err = p.once(ctx, env, func(s backend.Session) error {
		env.ids["cwd"] = s.Root()
		out := &JobPruneResult{RequestID: env.requestID, Target: env.target, CWD: s.Root()}
		request := map[string]any{
			"action": "prune", "root": s.Root(), "keep": req.Keep, "older_than_days": req.OlderThanDays, "prune_all": req.All,
		}
		if err := runJobHelper(ctx, s.Conn(), jobHelperTimeout, request, out); err != nil {
			return err
		}
		out.PrunedJobIDs = append([]string{}, out.PrunedJobIDs...) // An absent list has to be [] in JSON.
		p.jobLogs.drop(out.PrunedJobIDs)
		result = out
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func jobHelperCommand() string {
	return "/bin/sh -c " + pytext.ShellQuote(embedassets.MustScript("job_bootstrap.sh"))
}

// jobHelperInput returns the source of linux_job.py, preceded by its length in characters and followed by
// the request.
func jobHelperInput(request map[string]any) ([]byte, error) {
	data, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	source := embedassets.MustScript("linux_job.py")
	return fmt.Appendf(nil, "%d\n%s%s", utf8.RuneCountInString(source), source, escapeNonASCII(data)), nil
}

// escapeNonASCII keeps JSON readable for a Python that decodes its input with the encoding of the remote
// locale.
func escapeNonASCII(data []byte) string {
	var ascii strings.Builder
	for _, r := range string(data) {
		if r < utf8.RuneSelf {
			ascii.WriteRune(r)
			continue
		}
		for _, unit := range utf16.Encode([]rune{r}) {
			fmt.Fprintf(&ascii, `\u%04x`, unit)
		}
	}
	return ascii.String()
}

// runJobHelper runs linux_job.py on the target and decodes its answer into reply.
func runJobHelper(ctx context.Context, conn backend.Connection, timeout time.Duration, request map[string]any, reply any) error {
	input, err := jobHelperInput(request)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	done, err := conn.Run(ctx, jobHelperCommand(), input)
	if err != nil {
		return err
	}
	if status := done.ExitStatus; status == nil || *status != 0 {
		message := "Job helper failed; check status before retrying"
		switch {
		case status == nil:
		case *status == 127 && bytes.Contains(done.Stderr, []byte("GH_JOB_ERR=NO_PYTHON3")):
			message = "Remote background jobs require python3 (3.8+), which was not found on the remote host"
		case *status == 126 && bytes.Contains(done.Stderr, []byte("GH_JOB_ERR=OLD_PYTHON3")):
			message = "Remote background jobs require Python 3.8 or newer on the remote host"
		}
		return errs.New(errs.JobUnavailable, message)
	}
	var failure struct{ Error string }
	// Decoding null would succeed, so look for an object explicitly.
	if !bytes.HasPrefix(bytes.TrimSpace(done.Stdout), []byte("{")) || json.Unmarshal(done.Stdout, &failure) != nil {
		return errs.New(errs.JobUnavailable, "Invalid job helper response")
	}
	if failure.Error != "" {
		return errs.New(errs.JobNotFound, "Job ID is unknown or expired")
	}
	if json.Unmarshal(done.Stdout, reply) != nil {
		return errs.New(errs.JobUnavailable, "Invalid job helper response")
	}
	return nil
}

// jobLogCache keeps the known part of the logs that were read last. The zero value is ready to use.
type jobLogCache struct {
	mu   sync.Mutex
	logs []jobLog // The one that was read last is at the end.
}

type jobLog struct {
	name string // Path on the target.
	data []byte // Never changed.
}

func (c *jobLogCache) get(name string) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, log := range c.logs {
		if log.name == name {
			return log.data
		}
	}
	return nil
}

// put stores the start of a log and returns it, or what somebody else has stored if that is longer.
func (c *jobLogCache) put(name string, data []byte) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.logs = slices.DeleteFunc(c.logs, func(log jobLog) bool {
		if log.name == name && len(log.data) > len(data) {
			data = log.data
		}
		return log.name == name
	})
	if len(c.logs) >= maxJobLogs {
		c.logs = slices.Delete(c.logs, 0, 1)
	}
	c.logs = append(c.logs, jobLog{name, data})
	return data
}

// drop removes the logs of deleted jobs.
func (c *jobLogCache) drop(jobIDs []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.logs = slices.DeleteFunc(c.logs, func(log jobLog) bool {
		return slices.ContainsFunc(jobIDs, func(id string) bool { return strings.HasSuffix(log.name, "/"+id+"/log") })
	})
}
