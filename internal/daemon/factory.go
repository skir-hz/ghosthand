package daemon

import (
	"context"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/backend/ssh"
	"github.com/skir-hz/ghosthand/internal/backend/wsl"
	"github.com/skir-hz/ghosthand/internal/ops"
)

// projectSession runs actions on the real target of a project.
type projectSession struct {
	placeholderSession // Answers the actions that ops does not implement yet.
	project            *ops.Project
}

// newProjectSession is the ProjectFactory of the running daemon. The first action connects.
func newProjectSession(options SessionOptions) (Session, error) {
	var opener backend.Opener
	if options.Settings.IsWSL() {
		opener = wsl.NewOpener(options.Settings)
	} else {
		opener = ssh.NewOpener(options.Settings)
	}
	project := ops.NewProject(options.Settings, backend.NewManager(opener), options.SudoEnabled)
	return &projectSession{placeholderSession{options}, project}, nil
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
	}
	return s.placeholderSession.Call(ctx, action, args)
}

func (s *projectSession) Status() SessionStatus {
	target, connected := s.project.Target()
	return SessionStatus{Target: target, Connected: connected}
}

func (s *projectSession) Close() error { return s.project.Close() }
