package ops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/embedassets"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/sshtest"
)

const testJobID = "0123456789abcdef0123456789abcdef"

func jobLogPath(id string) string { return "/home/dev/jobs/" + id + "/log" }

// jobRequest reads what the client sends to the job helper.
func jobRequest(stdin io.Reader) (map[string]any, error) {
	data, err := io.ReadAll(stdin)
	if err != nil {
		return nil, err
	}
	header, rest, _ := bytes.Cut(data, []byte("\n"))
	size, err := strconv.Atoi(string(header))
	source := embedassets.MustScript("linux_job.py")
	if err != nil || size != len([]rune(source)) || !bytes.HasPrefix(rest, []byte(source)) {
		return nil, fmt.Errorf("bad helper source after %q", header)
	}
	var request map[string]any
	return request, json.Unmarshal(rest[len(source):], &request)
}

// helper answers job requests with JSON. It records the requests.
func (r *remote) helper(answer func(request map[string]any) string) *[]map[string]any {
	var mu sync.Mutex
	var requests []map[string]any
	r.job = func(cmd *sshtest.Command) int {
		request, err := jobRequest(cmd.Stdin)
		if err != nil {
			_, _ = io.WriteString(cmd.Stderr, err.Error())
			return 9
		}
		mu.Lock()
		requests = append(requests, request)
		mu.Unlock()
		return reply(answer(request), 0)(cmd)
	}
	return &requests
}

// setLog makes the helper report a job with the given log.
func (r *remote) setLog(state, content string) {
	r.FS.File(jobLogPath(testJobID), content)
	r.helper(func(map[string]any) string {
		return fmt.Sprintf(`{"state":%q,"exit_code":null,"duration_ms":7,"log_path":%q,"log_size":%d}`, state, jobLogPath(testJobID), len(content))
	})
}

func TestGoldenJobLogPageEnds(t *testing.T) {
	var cases struct {
		AlignLogPageEnd []struct {
			Name, Content string
			Offset        int
			RawEnd        int `json:"raw_end"`
			Expected      int
		} `json:"align_log_page_end"`
	}
	loadGolden(t, "pagination.json", &cases)
	if len(cases.AlignLogPageEnd) != 11 {
		t.Fatalf("%d cases", len(cases.AlignLogPageEnd))
	}
	for _, tc := range cases.AlignLogPageEnd {
		if got := alignLogPageEnd([]rune(tc.Content), tc.Offset, tc.RawEnd); got != tc.Expected {
			t.Errorf("%s: %d, want %d", tc.Name, got, tc.Expected)
		}
	}
}

func TestGoldenJobHelperCommand(t *testing.T) {
	var cases struct {
		Job []struct {
			Request map[string]any
			Stdin   string `json:"stdin_request"`
		}
	}
	loadGolden(t, "remote_commands.json", &cases)
	if len(cases.Job) == 0 {
		t.Fatal("no cases")
	}
	// Changed since the baseline as well.
	if got, want := jobHelperCommand(), "/bin/sh -c '"+embedassets.MustScript("job_bootstrap.sh")+"'"; got != want {
		t.Errorf("got command %q, want %q", got, want)
	}
	for _, tc := range cases.Job {
		var want bytes.Buffer
		source := embedassets.MustScript("linux_job.py") // Changed since the baseline, so its length differs.
		want.WriteString(strconv.Itoa(utf8.RuneCountInString(source)) + "\n" + source)
		if err := json.Compact(&want, []byte(tc.Stdin)); err != nil {
			t.Fatal(err)
		}
		got, err := jobHelperInput(tc.Request)
		if err != nil || !bytes.Equal(got, want.Bytes()) {
			t.Errorf("%v: input ends with %q, want %q", err, got[max(0, len(got)-200):], want.Bytes()[max(0, want.Len()-200):])
		}
	}
	got, err := jobHelperInput(map[string]any{"command": "echo 中😀 <&>\u2028\x7f"})
	if err != nil || !bytes.HasSuffix(got, []byte(`{"command":"echo \u4e2d\ud83d\ude00 \u003c\u0026\u003e\u2028`+"\x7f\"}")) {
		t.Errorf("%v: %q", err, got[len(got)-80:])
	}
}

func TestJobStart(t *testing.T) {
	r := newRemote(t, func(s *config.Settings) {
		s.WritableRoots = []string{"/data"}
		s.CommandBlacklist = []*regexp.Regexp{regexp.MustCompile("shutdown")}
	})
	r.FS.Dir("/srv/app/sub")
	r.FS.Dir("/mnt/disk")
	r.FS.Symlink("/data", "/mnt/disk")
	requests := r.helper(func(map[string]any) string { return `{"state":"running","exit_code":null,"duration_ms":null}` })
	got, err := r.JobStart(t.Context(), "make 中", "sub")
	if err != nil {
		t.Fatal(err)
	}
	wantOnlyKeys(t, "start", got, "request_id", "target", "cwd", "job_id", "state", "exit_code", "duration_ms")
	if got.State != "running" || got.CWD != "/srv/app/sub" || !hexIDRE.MatchString(got.JobID) {
		t.Errorf("got %+v", got)
	}
	want := map[string]any{"action": "start", "job_id": got.JobID, "root": "/srv/app", "command": "make 中", "cwd": "/srv/app/sub",
		"restrict_to_root": true, "cwd_roots": []string{"/srv/app"}}
	if toJSON((*requests)[0]) != toJSON(want) {
		t.Errorf("request %s, want %s", toJSON((*requests)[0]), toJSON(want))
	}
	// An absolute directory comes with the canonical forms of all writable roots.
	if got, err = r.JobStart(t.Context(), "make", "/data"); err != nil || got.CWD != "/mnt/disk" {
		t.Fatalf("%v, %+v", err, got)
	}
	if roots := toJSON((*requests)[1]["cwd_roots"]); roots != `["/srv/app","/mnt/disk"]` {
		t.Errorf("cwd_roots %s", roots)
	}

	for name, tc := range map[string]struct {
		command, cwd, code string
	}{
		"blank":     {" \n", "sub", errs.InvalidArgument},
		"NUL":       {"a\x00b", "sub", errs.InvalidArgument},
		"outside":   {"shutdown", "../x", errs.PathOutsideRoot},
		"blacklist": {"shutdown", "sub", errs.CommandBlocked},
	} {
		_, err := r.JobStart(t.Context(), tc.command, tc.cwd)
		wantDetails(t, name, err, tc.code, map[string]any{"cwd": tc.cwd})
	}
	_, err = r.JobStart(t.Context(), "make", "gone")
	public, _ := errs.As(err)
	if public == nil || public.ErrorCode != errs.PathNotFound {
		t.Fatalf("missing directory: %v", err)
	}
	id, _ := public.Details["job_id"].(string)
	wantDetails(t, "missing directory", err, errs.PathNotFound, map[string]any{"cwd": "/srv/app/gone", "job_id": id})
	if !hexIDRE.MatchString(id) || len(*requests) != 2 {
		t.Errorf("job ID %q after %d requests", id, len(*requests))
	}
}

func TestJobStartWithoutRestriction(t *testing.T) {
	r := newRemote(t, func(s *config.Settings) { s.Mode = config.ModeOpsTarget })
	r.FS.Dir("/etc")
	requests := r.helper(func(map[string]any) string { return `{"state":"running","exit_code":null,"duration_ms":null}` })
	got, err := r.JobStart(t.Context(), "id", "/etc")
	if err != nil || got.CWD != "/etc" {
		t.Fatalf("%v, %+v", err, got)
	}
	request := (*requests)[0]
	if _, ok := request["cwd_roots"]; ok || request["restrict_to_root"] != false {
		t.Errorf("request %v", request)
	}
}

func TestJobKill(t *testing.T) {
	r := newRemote(t, nil)
	requests := r.helper(func(map[string]any) string { return `{"state":"killed","exit_code":-15,"duration_ms":1500}` })
	got, err := r.JobKill(t.Context(), testJobID)
	if err != nil {
		t.Fatal(err)
	}
	wantOnlyKeys(t, "kill", got, "request_id", "target", "job_id", "state", "exit_code", "duration_ms")
	if got.State != "killed" || *got.ExitCode != -15 || *got.DurationMS != 1500 || got.JobID != testJobID {
		t.Errorf("got %+v", got)
	}
	if want := map[string]any{"action": "kill", "job_id": testJobID, "root": "/srv/app"}; toJSON((*requests)[0]) != toJSON(want) {
		t.Errorf("request %v", (*requests)[0])
	}
	_, err = r.JobKill(t.Context(), strings.ToUpper(testJobID))
	wantDetails(t, "invalid ID", err, errs.InvalidArgument, map[string]any{"job_id": strings.ToUpper(testJobID)})
}

func TestJobStatusPages(t *testing.T) {
	r := newRemote(t, func(s *config.Settings) { s.OutputLimit = 100 })
	r.setLog("exited", strings.Repeat("一二三\r\n", 50)+"password=hunter2")
	full := strings.Repeat("一二三\r\n", 50) + "password=[REDACTED]"
	var text string
	for offset := 0; offset < len([]rune(full)); {
		got, err := r.JobStatus(t.Context(), JobStatusRequest{JobID: testJobID, Offset: offset})
		if err != nil {
			t.Fatal(err)
		}
		wantOnlyKeys(t, "page", got, "request_id", "target", "job_id", "state", "exit_code", "duration_ms", "content", "offset",
			"next_offset", "available_chars", "log_truncated", "page_limit")
		if got.Offset != offset || got.NextOffset <= offset || got.PageLimit != 100 || got.AvailableChars != len([]rune(full)) || got.LogTruncated {
			t.Fatalf("got %+v", got)
		}
		text, offset = text+got.Content, got.NextOffset
	}
	if text != full {
		t.Errorf("got %q", text)
	}
	end, err := r.JobStatus(t.Context(), JobStatusRequest{JobID: testJobID, Offset: len([]rune(full)), Length: intp(1 << 40)})
	if err != nil || end.Content != "" || end.NextOffset != end.Offset || end.PageLimit != config.MaxOutputOverrideChars || end.LengthClampedFrom == nil || *end.LengthClampedFrom != 1<<40 {
		t.Errorf("at the end: %v, %+v", err, end)
	}
	page, err := r.JobStatus(t.Context(), JobStatusRequest{JobID: testJobID, Length: intp(4)})
	if err != nil || page.Content != "一二三" {
		t.Errorf("a page must not separate a CRLF: %v, %+v", err, page)
	}
	if opened := len(r.FS.Opened()); opened != 1 {
		t.Errorf("the log was read %d times", opened)
	}

	for name, tc := range map[string]struct {
		req    JobStatusRequest
		fields []string
	}{
		"ID first":        {JobStatusRequest{JobID: "x", Offset: -1}, nil},
		"offset":          {JobStatusRequest{JobID: testJobID, Offset: -1}, nil},
		"tail":            {JobStatusRequest{JobID: testJobID, TailLines: intp(-1)}, nil},
		"tail and offset": {JobStatusRequest{JobID: testJobID, TailLines: intp(1), Offset: 1}, nil},
		"tail and length": {JobStatusRequest{JobID: testJobID, TailLines: intp(1), Length: intp(1)}, nil},
		"length":          {JobStatusRequest{JobID: testJobID, Length: intp(0)}, []string{"length"}},
		"past the end":    {JobStatusRequest{JobID: testJobID, Offset: 1 << 40}, nil},
	} {
		want := map[string]any{"job_id": tc.req.JobID}
		if tc.fields != nil {
			want["fields"] = tc.fields
		}
		_, err := r.JobStatus(t.Context(), tc.req)
		wantDetails(t, name, err, errs.InvalidArgument, want)
	}
}

func TestJobStatusTail(t *testing.T) {
	r := newRemote(t, func(s *config.Settings) { s.OutputLimit = 100 })
	lines := "first\none\u2028two\r\n" + strings.Repeat("长", 90) + "\nend\n"
	r.setLog("exited", lines)
	size := len([]rune(lines))
	for _, tc := range []struct {
		count int
		want  string
		cut   bool
	}{
		{0, "", false}, {1, "end\n", false}, {2, strings.Repeat("长", 90) + "\nend\n", false},
		{3, strings.Repeat("长", 90) + "\nend\n", false}, {1 << 40, strings.Repeat("长", 90) + "\nend\n", true},
	} {
		if tc.count == 3 { // "two\r\n" reaches the limit exactly.
			tc.want = "two\r\n" + tc.want
		}
		if tc.count > 3 {
			tc.want = "two\r\n" + tc.want
		}
		got, err := r.JobStatus(t.Context(), JobStatusRequest{JobID: testJobID, TailLines: intp(tc.count)})
		if err != nil {
			t.Fatal(err)
		}
		wantOnlyKeys(t, "tail", got, "request_id", "target", "job_id", "state", "exit_code", "duration_ms", "content", "offset",
			"next_offset", "available_chars", "log_truncated")
		if got.Content != tc.want || got.LogTruncated != tc.cut || got.NextOffset != size || got.Offset != size-len([]rune(tc.want)) {
			t.Errorf("%d lines: %+v", tc.count, got)
		}
	}
	for limit, want := range map[int]int{100: 100, 12_000: 12_000, 20_000: 16_000} {
		r := newRemote(t, func(s *config.Settings) { s.OutputLimit = limit })
		r.setLog("exited", "x\n"+strings.Repeat("长", 20_000))
		got, err := r.JobStatus(t.Context(), JobStatusRequest{JobID: testJobID, TailLines: intp(5)})
		if err != nil || got.Content != strings.Repeat("长", want) || !got.LogTruncated {
			t.Errorf("limit %d: %v, %d bytes", limit, err, len(got.Content))
		}
	}
}

func TestJobStatusOfGrowingLog(t *testing.T) {
	r := newRemote(t, nil)
	var reads atomic.Int64
	r.FS.OnRead = func(_ string, offset int64) error { reads.Store(offset); return nil }
	for _, tc := range []struct{ state, log, want string }{
		{"running", "a\npassword=hun", "a\n"},
		{"running", "a\npassword=hunter2\nb\r", "a\npassword=[REDACTED]\n"}, // Maybe half of a CRLF.
		{"running", "a\npassword=hunter2\nb\r\n中\xe4", "a\npassword=[REDACTED]\nb\r\n"},
		{"lost", "a\npassword=hunter2\nb\r\n中\xe4\xb8\xad\r5%\r6%", "a\npassword=[REDACTED]\nb\r\n中中\r5%\r"},
		{"exited", "a\npassword=hunter2\nb\r\n中\xe4\xb8\xad\r5%\r6%\xe4", "a\npassword=[REDACTED]\nb\r\n中中\r5%\r6%\uFFFD"},
	} {
		known := int64(len(r.jobLogs.get(jobLogPath(testJobID))))
		r.setLog(tc.state, tc.log)
		got, err := r.JobStatus(t.Context(), JobStatusRequest{JobID: testJobID})
		if err != nil || got.Content != tc.want || got.NextOffset != got.AvailableChars || got.State != tc.state {
			t.Errorf("%q: %v, %+v", tc.log, err, got)
		}
		if reads.Load() < known {
			t.Errorf("%q: read from %d, but %d bytes were known", tc.log, reads.Load(), known)
		}
	}
}

func TestJobStatusOfLongLog(t *testing.T) {
	r := newRemote(t, nil)
	log := strings.Repeat("secret=x\n", jobLogLimit/9+1)[:jobLogLimit]
	for extra, truncated := range map[string]bool{"": false, "y": true} {
		_ = r.jobLogs.put(jobLogPath(testJobID), nil)
		r.jobLogs.drop([]string{testJobID})
		r.setLog("running", log+extra)
		got, err := r.JobStatus(t.Context(), JobStatusRequest{JobID: testJobID, TailLines: intp(1)})
		if err != nil {
			t.Fatal(err)
		}
		// Redaction makes the log longer than its limit, which is no truncation. An incomplete line at the
		// limit is only final if the log has stopped to grow.
		complete := strings.Count(log, "\n")
		available := complete * len("secret=[REDACTED]\n")
		if truncated {
			rest := NewRedactedOutputBuffer(1000)
			rest.Append(log[complete*9:], true)
			available += len(rest.Display())
		}
		if got.LogTruncated != truncated || got.AvailableChars != available {
			t.Errorf("%q more: truncated %v, %d characters, want %d", extra, got.LogTruncated, got.AvailableChars, available)
		}
	}
}

func TestJobStatusConcurrently(t *testing.T) {
	r := newRemote(t, nil)
	log := strings.Repeat("0123456789\n", 20_000)
	r.FS.File(jobLogPath(testJobID), log)
	var polls atomic.Int64
	r.helper(func(map[string]any) string {
		size := min(int(polls.Add(1))*11_000, len(log))
		return fmt.Sprintf(`{"state":"running","exit_code":null,"duration_ms":null,"log_path":%q,"log_size":%d}`, jobLogPath(testJobID), size)
	})
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			for offset := range 4 {
				got, err := r.JobStatus(t.Context(), JobStatusRequest{JobID: testJobID, Offset: offset * 1100, Length: intp(1100)})
				if err != nil || got.Content != log[:1100] {
					t.Errorf("%v, %+v", err, got)
				}
			}
		})
	}
	group.Wait()
	if known := r.jobLogs.get(jobLogPath(testJobID)); string(known) != log {
		t.Errorf("%d bytes are known, want %d", len(known), len(log))
	}
}

func TestJobLogCache(t *testing.T) {
	var cache jobLogCache
	for i := range 10 {
		cache.put(jobLogPath(strconv.Itoa(i)), []byte{byte(i)})
	}
	if len(cache.logs) != maxJobLogs || cache.get(jobLogPath("1")) != nil || cache.get(jobLogPath("2")) == nil {
		t.Errorf("%d logs", len(cache.logs))
	}
	if got := cache.put(jobLogPath("2"), nil); len(got) != 1 {
		t.Error("a shorter copy replaced a longer one")
	}
	cache.put(jobLogPath("new"), nil) // Now 3 is the oldest one.
	if cache.get(jobLogPath("2")) == nil || cache.get(jobLogPath("3")) != nil {
		t.Error("the wrong log was removed")
	}
	cache.drop([]string{"4", "w", "gone"})
	if cache.get(jobLogPath("4")) != nil || len(cache.logs) != maxJobLogs-1 {
		t.Errorf("%d logs after dropping one", len(cache.logs))
	}
}

func TestJobList(t *testing.T) {
	r := newRemote(t, nil)
	long := "password=hunter2 " + strings.Repeat("x", 180)
	requests := r.helper(func(map[string]any) string {
		return `{"jobs":[{"job_id":"a","state":"running","exit_code":null,"duration_ms":null,"log_size":3,"created_at":1700000000.25,"finished_at":null,"cwd":"/srv/app","command":` +
			strconv.Quote(long) + `},{"job_id":"b","state":"exited","exit_code":0,"duration_ms":5,"log_size":0,"created_at":1.5,"finished_at":2.5,"cwd":null,"command":null}],"truncated":true,"total_jobs":9}`
	})
	got, err := r.JobList(t.Context(), 2, "all")
	if err != nil {
		t.Fatal(err)
	}
	wantOnlyKeys(t, "list", got, "request_id", "target", "cwd", "jobs", "truncated", "total_jobs")
	want := `[{"job_id":"a","state":"running","exit_code":null,"duration_ms":null,"log_size":3,"created_at":1700000000.25,"finished_at":null,"cwd":"/srv/app","command":` +
		strconv.Quote("password=[REDACTED]") +
		`},{"job_id":"b","state":"exited","exit_code":0,"duration_ms":5,"log_size":0,"created_at":1.5,"finished_at":2.5,"cwd":null,"command":null}]`
	if toJSON(got.Jobs) != want || !got.Truncated || got.TotalJobs != 9 || got.CWD != "/srv/app" {
		t.Errorf("got %s", toJSON(got))
	}
	if want := map[string]any{"action": "list", "root": "/srv/app", "max_results": 2, "state": "all"}; toJSON((*requests)[0]) != toJSON(want) {
		t.Errorf("request %v", (*requests)[0])
	}
	r.helper(func(map[string]any) string { return `{"jobs":[],"truncated":false,"total_jobs":0}` })
	if got, err := r.JobList(t.Context(), 500, "finished"); err != nil || !strings.Contains(toJSON(got), `"jobs":[],"truncated":false,"total_jobs":0`) {
		t.Errorf("no jobs: %v, %s", err, toJSON(got))
	}
	for _, tc := range []struct {
		count int
		state string
	}{{0, "all"}, {501, "all"}, {1, "lost"}} {
		_, err := r.JobList(t.Context(), tc.count, tc.state)
		wantDetails(t, "invalid", err, errs.InvalidArgument, map[string]any{"cwd": "."})
	}
}

func TestJobPrune(t *testing.T) {
	r := newRemote(t, nil)
	r.setLog("exited", "old\n")
	if _, err := r.JobStatus(t.Context(), JobStatusRequest{JobID: testJobID}); err != nil {
		t.Fatal(err)
	}
	r.jobLogs.put(jobLogPath("other"), []byte("x"))
	requests := r.helper(func(map[string]any) string {
		return `{"pruned_job_ids":["` + testJobID + `"],"pruned_count":1,"kept_count":2,"running_count":3,"freed_bytes":4}`
	})
	days := 0.5
	got, err := r.JobPrune(t.Context(), JobPruneRequest{Keep: intp(0), OlderThanDays: &days})
	if err != nil {
		t.Fatal(err)
	}
	wantOnlyKeys(t, "prune", got, "request_id", "target", "cwd", "pruned_job_ids", "pruned_count", "kept_count", "running_count", "freed_bytes")
	if !slices.Equal(got.PrunedJobIDs, []string{testJobID}) || got.PrunedCount != 1 || got.KeptCount != 2 || got.RunningCount != 3 || got.FreedBytes != 4 {
		t.Errorf("got %+v", got)
	}
	if r.jobLogs.get(jobLogPath(testJobID)) != nil || r.jobLogs.get(jobLogPath("other")) == nil {
		t.Error("only the log of the deleted job may be forgotten")
	}
	r.helper(func(map[string]any) string {
		return `{"pruned_job_ids":[],"pruned_count":0,"kept_count":0,"running_count":0,"freed_bytes":0}`
	})
	if got, err := r.JobPrune(t.Context(), JobPruneRequest{All: true}); err != nil || !strings.Contains(toJSON(got), `"pruned_job_ids":[],`) {
		t.Errorf("nothing deleted: %v, %s", err, toJSON(got))
	}
	if want := map[string]any{"action": "prune", "root": "/srv/app", "keep": 0, "older_than_days": 0.5, "prune_all": false}; toJSON((*requests)[0]) != toJSON(want) {
		t.Errorf("request %v", (*requests)[0])
	}
	number := func(n float64) *float64 { return &n }
	for name, req := range map[string]JobPruneRequest{
		"all and keep": {All: true, Keep: intp(1)}, "all and days": {All: true, OlderThanDays: number(1)}, "keep": {Keep: intp(-1)},
		"days": {OlderThanDays: number(-0.1)}, "NaN": {OlderThanDays: number(math.NaN())}, "infinite": {OlderThanDays: number(math.Inf(1))},
	} {
		_, err := r.JobPrune(t.Context(), req)
		wantDetails(t, name, err, errs.InvalidArgument, map[string]any{"cwd": "."})
	}
}

// jobCalls runs every job operation.
func (r *remote) jobCalls() map[string]func(context.Context) error {
	return map[string]func(context.Context) error{
		"start": func(ctx context.Context) error { _, err := r.JobStart(ctx, "make", "."); return err },
		"kill":  func(ctx context.Context) error { _, err := r.JobKill(ctx, testJobID); return err },
		"status": func(ctx context.Context) error {
			_, err := r.JobStatus(ctx, JobStatusRequest{JobID: testJobID})
			return err
		},
		"list":  func(ctx context.Context) error { _, err := r.JobList(ctx, 1, "all"); return err },
		"prune": func(ctx context.Context) error { _, err := r.JobPrune(ctx, JobPruneRequest{}); return err },
	}
}

func TestJobHelperFailures(t *testing.T) {
	r := newRemote(t, nil)
	for name, tc := range map[string]struct {
		stdout, stderr string
		status         int
		code, message  string
	}{
		"no python":     {"", "GH_JOB_ERR=NO_PYTHON3\n", 127, errs.JobUnavailable, "Remote background jobs require python3 (3.8+), which was not found on the remote host"},
		"old python":    {"", "GH_JOB_ERR=OLD_PYTHON3\n", 126, errs.JobUnavailable, "Remote background jobs require Python 3.8 or newer on the remote host"},
		"other status":  {"{}", "GH_JOB_ERR=NO_PYTHON3\n", 1, errs.JobUnavailable, "Job helper failed; check status before retrying"},
		"no status":     {"{}", "", sshtest.NoStatus, errs.JobUnavailable, "Job helper failed; check status before retrying"},
		"no JSON":       {"Welcome\n{}", "", 0, errs.JobUnavailable, "Invalid job helper response"},
		"null":          {"null\n", "", 0, errs.JobUnavailable, "Invalid job helper response"},
		"list":          {"[]", "", 0, errs.JobUnavailable, "Invalid job helper response"},
		"empty":         {"", "", 0, errs.JobUnavailable, "Invalid job helper response"},
		"job not found": {`{"error":"JOB_NOT_FOUND"}`, "", 0, errs.JobNotFound, "Job ID is unknown or expired"},
	} {
		calls := 0
		r.job = func(cmd *sshtest.Command) int {
			_, _ = io.Copy(io.Discard, cmd.Stdin)
			calls++
			_, _ = io.WriteString(cmd.Stderr, tc.stderr)
			return reply(tc.stdout, tc.status)(cmd)
		}
		for action, call := range r.jobCalls() {
			calls = 0
			public, ok := errs.As(call(t.Context()))
			if !ok || public.ErrorCode != tc.code || public.Message != tc.message || public.Details["request_id"] == nil || calls != 1 {
				t.Errorf("%s, %s: %+v after %d calls", name, action, public, calls)
			}
		}
	}
}

// TestJobTimeouts runs on a fake clock, so it does not wait.
func TestJobTimeouts(t *testing.T) {
	queries := map[string]bool{"status": true, "list": true}
	hang := func(ctx context.Context, _ string) (backend.CompletedProcess, error) {
		<-ctx.Done()
		return backend.CompletedProcess{}, ctx.Err()
	}
	fail := func(err error) func(context.Context, string) (backend.CompletedProcess, error) {
		return func(context.Context, string) (backend.CompletedProcess, error) {
			return backend.CompletedProcess{}, err
		}
	}
	for name, tc := range map[string]struct {
		query, change time.Duration // Until the error.
		openErr       error
		run           func(context.Context, string) (backend.CompletedProcess, error)
		code          string
	}{
		"helper":     {query: 30 * time.Second, change: 15 * time.Second, run: hang, code: errs.Timeout},
		"backend":    {run: fail(backend.Wrap(backend.ErrTimeout, nil)), code: errs.Timeout},
		"connecting": {openErr: backend.Wrap(backend.ErrTimeout, context.DeadlineExceeded), code: errs.Timeout},
		"deadline":   {openErr: context.DeadlineExceeded, code: errs.Timeout},
		"other":      {run: fail(backend.Wrap(backend.ErrIO, nil)), code: errs.IOError},
		"lost":       {run: fail(backend.Wrap(backend.ErrConnectionLost, nil)), code: errs.ConnectionFailed},
	} {
		synctest.Test(t, func(t *testing.T) {
			settings := &config.Settings{WSLDistro: "*", Root: "/srv/app", OutputLimit: 12_000, MaxConcurrentExec: 4}
			sessions := backend.NewManager(resultOpener{wslFake{&fakeSession{run: tc.run}, backend.WSLInfo{}}, tc.openErr})
			r := &remote{Project: NewProject(settings, sessions, false, t.TempDir())}
			for action, call := range r.jobCalls() {
				began := time.Now()
				public, ok := errs.As(call(t.Context()))
				if !ok || public.ErrorCode != tc.code {
					t.Errorf("%s, %s: got %v, want %s", name, action, public, tc.code)
					continue
				}
				if tc.code == errs.Timeout && public.Message != "WSL operation timed out" {
					t.Errorf("%s, %s: message %q", name, action, public.Message)
				}
				want := tc.change
				if queries[action] {
					want = tc.query
				}
				if took := time.Since(began); took != want {
					t.Errorf("%s, %s: failed after %v, want %v", name, action, took, want)
				}
				recovery, found := public.Details["recovery"]
				if want := queries[action] && tc.code == errs.Timeout; found != want || want && recovery != jobQueryRecovery {
					t.Errorf("%s, %s: recovery %v", name, action, recovery)
				}
			}
		})
	}
}

// resultOpener returns a fixed session or error.
type resultOpener struct {
	session backend.Session
	err     error
}

func (o resultOpener) Open(context.Context) (backend.Session, error) { return o.session, o.err }

// TestJobsAfterConnectionLoss checks that only operations without side effects are repeated.
func TestJobsAfterConnectionLoss(t *testing.T) {
	r := newRemote(t, nil)
	for action, call := range r.jobCalls() {
		if _, err := r.List(t.Context(), ".", 1); err != nil { // Connects.
			t.Fatal(err)
		}
		var calls atomic.Int32
		r.job = func(cmd *sshtest.Command) int {
			_, _ = io.Copy(io.Discard, cmd.Stdin)
			calls.Add(1)
			r.Drop()
			<-cmd.Closed
			return sshtest.NoStatus
		}
		before, want := r.Accepted(), 0
		if action == "status" || action == "list" {
			want = 1
		}
		err := call(t.Context())
		if !errs.IsCode(err, errs.ConnectionFailed) || r.Accepted()-before != want || int(calls.Load()) != 1+want {
			t.Errorf("%s: %v after %d calls and %d reconnects", action, err, calls.Load(), r.Accepted()-before)
		}
		if public, _ := errs.As(err); action == "start" && (public == nil || public.Details["job_id"] == nil) {
			t.Error("the ID of a job that may have started is unknown")
		}
	}

	// The second attempt succeeds.
	r.FS.File(jobLogPath(testJobID), "done\n")
	for action, call := range map[string]func() (any, error){
		"status": func() (any, error) { return r.JobStatus(t.Context(), JobStatusRequest{JobID: testJobID}) },
		"list":   func() (any, error) { return r.JobList(t.Context(), 5, "all") },
	} {
		if _, err := r.List(t.Context(), ".", 1); err != nil { // Connects.
			t.Fatal(err)
		}
		var calls atomic.Int32
		r.job = func(cmd *sshtest.Command) int {
			request, err := jobRequest(cmd.Stdin)
			if calls.Add(1) == 1 {
				r.Drop()
				<-cmd.Closed
				return sshtest.NoStatus
			}
			if err != nil || request["action"] != action {
				t.Errorf("%s: the repeated request is %v, %v", action, request, err)
			}
			if action == "list" {
				return reply(`{"jobs":[{"job_id":"a","state":"running","log_size":5,"created_at":1.5}],"truncated":false,"total_jobs":1}`, 0)(cmd)
			}
			return reply(fmt.Sprintf(`{"state":"exited","exit_code":0,"duration_ms":7,"log_path":%q,"log_size":5}`, jobLogPath(testJobID)), 0)(cmd)
		}
		before := r.Accepted()
		got, err := call()
		if err != nil || calls.Load() != 2 || r.Accepted()-before != 1 {
			t.Errorf("%s: %v after %d calls and %d reconnects", action, err, calls.Load(), r.Accepted()-before)
			continue
		}
		switch got := got.(type) {
		case *JobStatusResult:
			if got.State != "exited" || *got.ExitCode != 0 || got.Content != "done\n" || got.Target == "" {
				t.Errorf("got %s", toJSON(got))
			}
		case *JobListResult:
			if len(got.Jobs) != 1 || got.Jobs[0].JobID != "a" || got.TotalJobs != 1 || got.CWD != "/srv/app" {
				t.Errorf("got %s", toJSON(got))
			}
		}
	}
}

func TestJobCancellation(t *testing.T) {
	r := newRemote(t, nil)
	started := make(chan struct{})
	r.job = func(cmd *sshtest.Command) int {
		started <- struct{}{}
		<-cmd.Closed
		return sshtest.NoStatus
	}
	for action, call := range r.jobCalls() {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- call(ctx) }()
		<-started
		cancel()
		select {
		case err := <-done:
			if _, structured := errs.As(err); structured || !errors.Is(err, context.Canceled) {
				t.Errorf("%s: %v", action, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s does not end", action)
		}
	}
}
