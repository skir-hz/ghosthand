package daemon

import (
	"context"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/backend/ssh"
	"github.com/skir-hz/ghosthand/internal/backend/wsl"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/ops"
	"github.com/skir-hz/ghosthand/internal/unifieddiff"
)

// projectSession runs actions on the real target of a project.
type projectSession struct{ project *ops.Project }

// newProjectSession is the ProjectFactory of the running daemon. The first action connects.
func newProjectSession(options SessionOptions) (Session, error) {
	var opener backend.Opener
	if options.Settings.IsWSL() {
		opener = wsl.NewOpener(options.Settings)
	} else {
		opener = ssh.NewOpener(options.Settings)
	}
	project := ops.NewProject(options.Settings, backend.NewManager(opener), options.SudoEnabled, options.OutputCacheDir)
	return &projectSession{project}, nil
}

func (s *projectSession) Call(ctx context.Context, action string, args Args) (any, error) {
	switch action {
	case "info":
		return s.project.Info(ctx)
	case "ls":
		return s.project.List(ctx, args["rel_path"].(string), args["max_entries"].(int))
	case "stat":
		return s.project.Stat(ctx, args["rel_path"].(string), args["include_sha256"].(bool))
	case "search":
		globs, _ := args["globs"].([]string)
		paths, _ := args["paths"].([]string)
		return s.project.Search(ctx, ops.SearchRequest{
			Pattern: args["pattern"].(string), SubPath: args["sub_path"].(string), Paths: paths,
			MaxResults: args["max_results"].(int), IncludeHidden: args["include_hidden"].(bool),
			Regex: args["regex"].(bool), IgnoreCase: args["ignore_case"].(bool), Globs: globs,
		})
	case "read":
		return s.project.Read(ctx, ops.ReadRequest{
			Path: args["rel_path"].(string), StartLine: args["start_line"].(int), EndLine: args.optionalInt("end_line"),
			TailLines: args.optionalInt("tail_lines"), TailBytes: args.optionalInt("tail_bytes"),
			MaxChars: args.optionalInt("max_chars"),
		})
	case "read_files":
		return s.project.ReadFiles(ctx, args["files"].([]FileRange), args.optionalInt("max_chars"))
	case "write":
		return s.project.Write(ctx, ops.WriteRequest{
			Path: args["rel_path"].(string), Content: args["content"].(string),
			ExpectedSHA256: args.optionalString("expected_sha256"), CreateOnly: args["create_only"].(bool),
		})
	case "patch":
		return s.project.Patch(ctx, args["rel_path"].(string), args["edits"].([]unifieddiff.Edit), args["expected_sha256"].(string))
	case "push":
		return s.project.Push(ctx, ops.PushRequest{
			LocalPath: args["local_path"].(string), Path: args["rel_path"].(string),
			ExpectedSHA256: args.optionalString("expected_sha256"), CreateOnly: args["create_only"].(bool),
			Mode: args.optionalInt("mode"),
		})
	case "pull":
		return s.project.Pull(ctx, args["rel_path"].(string), args["local_path"].(string), args["force"].(bool))
	case "sync":
		excludes, _ := args["excludes"].([]string)
		return s.project.Sync(ctx, ops.SyncRequest{
			LocalDir: args["local_dir"].(string), Path: args["rel_path"].(string),
			Delete: args["delete"].(bool), DryRun: args["dry_run"].(bool), Excludes: excludes,
			Chown: args.optionalString("chown"), Mode: args.optionalInt("mode"), Concurrency: args["concurrency"].(int),
		})
	case "exec":
		return s.project.Exec(ctx, ops.ExecRequest{
			Command: args["command"].(string), CWD: args["cwd"].(string), Timeout: args["timeout"].(int),
			MaxOutputChars: args.optionalInt("max_output_chars"), MergeStderr: args["merge_stderr"].(bool),
			Stdin: args.optionalString("stdin"),
		})
	case "output":
		return s.project.Output(ctx, ops.OutputRequest{
			OutputID: args["output_id"].(string), Stream: args["stream"].(string), Offset: args["offset"].(int),
			Length: args.optionalInt("length"), OmittedOnly: args["omitted_only"].(bool),
		})
	case "job_start":
		return s.project.JobStart(ctx, args["command"].(string), args["cwd"].(string))
	case "job_status":
		return s.project.JobStatus(ctx, ops.JobStatusRequest{
			JobID: args["job_id"].(string), Offset: args["offset"].(int), Length: args.optionalInt("length"),
			TailLines: args.optionalInt("tail_lines"),
		})
	case "job_kill":
		return s.project.JobKill(ctx, args["job_id"].(string))
	case "job_list":
		return s.project.JobList(ctx, args["max_results"].(int), args["state"].(string))
	case "job_prune":
		return s.project.JobPrune(ctx, ops.JobPruneRequest{
			Keep: args.optionalInt("keep"), OlderThanDays: args.optionalFloat64("older_than_days"), All: args["prune_all"].(bool),
		})
	case "sudo":
		return s.project.Sudo(ctx, ops.SudoRequest{
			Argv: args["argv"].([]string), CWD: args["cwd"].(string), Timeout: args["timeout"].(int),
		})
	}
	return nil, errs.New(errs.InvalidArgument, "Unknown action")
}

func (s *projectSession) Status() SessionStatus {
	target, connected := s.project.Target()
	return SessionStatus{Target: target, Connected: connected}
}

func (s *projectSession) Close() error { return s.project.Close() }
