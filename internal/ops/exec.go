package ops

import (
	"context"

	"github.com/skir-hz/ghosthand/internal/backend"
)

// Exec runs a command and collects its output. If that is truncated, Output returns the rest. A
// command that exceeds its time limit is no error. See Executor.Exec for the rest.
func (p *Project) Exec(ctx context.Context, req ExecRequest) (result *ExecResult, err error) {
	env := p.newSubject("cwd", req.CWD)
	defer p.explain(env, &err)
	result, err = p.executor.exec(ctx, req, func(s backend.Session, cwd string) {
		env.setTarget(s.Target())
		env.ids["cwd"] = cwd
	})
	if err != nil {
		return nil, err
	}
	result.RequestID, result.Target = env.requestID, env.target
	return result, nil
}

// OutputRequest selects a page of truncated output. See OutputCache.Page.
type OutputRequest struct {
	OutputID    string
	Stream      string // "stdout" or "stderr".
	Offset      int
	Length      *int
	OmittedOnly bool
}

// OutputResult is a page of truncated output.
type OutputResult struct {
	RequestID string `json:"request_id"`
	Target    string `json:"target"`
	OutputID  string `json:"output_id"`
	*OutputPage
}

// Output returns a page of the truncated output of an earlier command. It does not connect.
func (p *Project) Output(_ context.Context, req OutputRequest) (result *OutputResult, err error) {
	env := p.newSubject("output_id", req.OutputID)
	defer p.explain(env, &err)
	page, err := p.outputs.Page(req.OutputID, req.Stream, req.Offset, req.Length, p.settings.OutputLimit, req.OmittedOnly)
	if err != nil {
		return nil, err
	}
	return &OutputResult{env.requestID, env.target, req.OutputID, page}, nil
}
