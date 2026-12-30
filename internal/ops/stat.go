package ops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/embedassets"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/pytext"
)

const (
	// fileChunkSize is large enough for the backend to split a read into concurrent requests.
	fileChunkSize   = 256 * 1024
	ownerCacheLimit = 256
)

// StatResult holds the metadata of one path. Values that the target does not know are null.
type StatResult struct {
	Type        string   `json:"type"`
	Size        *int64   `json:"size"`
	Permissions *uint32  `json:"permissions"`
	Mode        *string  `json:"mode"` // Permissions in octal.
	UID         *uint32  `json:"uid"`
	GID         *uint32  `json:"gid"`
	User        *string  `json:"user"`
	Group       *string  `json:"group"`
	MTime       *float64 `json:"mtime"`
	SHA256      *string  `json:"sha256"` // Only for regular files, and only on request.
	*symlinkInfo
	*Envelope
}

// symlinkInfo is part of the result for symlinks only. TargetType is null for a dangling symlink.
type symlinkInfo struct {
	Target     *string `json:"symlink_target"`
	TargetType *string `json:"target_type"`
}

// Stat returns metadata of a path without following a symlink at its end. A symlink that leads out of
// the allowed directories is an error, even if only its own metadata would be returned.
func (p *Project) Stat(ctx context.Context, relPath string, includeSHA256 bool) (result *StatResult, err error) {
	env := p.newEnvelope(relPath)
	defer p.explain(env, &err)
	parsed, err := parseReadPath(relPath, p.settings)
	if err != nil {
		return nil, err
	}
	err = p.readOnly(ctx, env, func(s backend.Session) error {
		attrs, link, err := p.inspect(ctx, s, env, parsed)
		if err != nil {
			return err
		}
		result = &StatResult{
			Type: entryType(attrs.Type), Size: optional(attrs.Size, attrs.HasSize),
			Permissions: optional(attrs.Mode, attrs.HasMode), Mode: optional(fmt.Sprintf("%04o", attrs.Mode), attrs.HasMode),
			UID: optional(attrs.UID, attrs.HasUID), GID: optional(attrs.GID, attrs.HasGID),
			MTime: optional(attrs.MTime, attrs.HasMTime), symlinkInfo: link, Envelope: env,
		}
		probe, err := p.probeFile(ctx, s, env.Path, attrs, includeSHA256 && attrs.Type == backend.Regular)
		if err != nil {
			return err
		}
		result.User, result.Group, result.SHA256 = probe.user, probe.group, probe.sha256
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// inspect resolves everything but a symlink at the end of parsed, leaves the result in env.Path, and
// returns its attributes. The symlink info is nil for anything else.
func (p *Project) inspect(ctx context.Context, s backend.Session, env *Envelope, parsed string) (backend.FileAttrs, *symlinkInfo, error) {
	none := backend.FileAttrs{}
	fs := s.FS()
	env.Path = absolutePath(s, parsed)
	if parsed == "." || parsed == "/" { // There is no last component to look at separately.
		resolved, err := resolveReadPath(ctx, s, parsed, p.settings)
		if err != nil {
			return none, nil, err
		}
		env.Path = resolved
		attrs, err := fs.Lstat(ctx, resolved)
		return attrs, nil, err
	}

	candidate, allowed, err := p.statCandidate(ctx, s, parsed)
	if err != nil {
		return none, nil, err
	}
	env.Path = candidate
	attrs, err := fs.Lstat(ctx, candidate)
	if err != nil {
		return none, nil, err
	}
	resolved, err := fs.Realpath(ctx, candidate)
	if attrs.Type != backend.Symlink {
		if err != nil {
			return none, nil, err
		}
		if !isCanonical(resolved) || !allowed.contains(resolved) {
			return none, nil, errs.New(errs.PathOutsideRoot, "Path resolves outside allowed root")
		}
		env.Path = resolved
		return attrs, nil, nil
	}

	outside := errs.New(errs.PathOutsideRoot, "Symlink resolves outside allowed root")
	link := &symlinkInfo{}
	if errors.Is(err, backend.ErrNotFound) {
		// The symlink is dangling, so nothing but its text tells where it leads.
		if link.Target, err = readlink(ctx, fs, candidate); err != nil {
			return none, nil, err
		}
		if link.Target != nil {
			target := *link.Target
			if !path.IsAbs(target) {
				target = path.Dir(candidate) + "/" + target
			}
			if !allowed.contains(path.Clean(target)) {
				return none, nil, outside
			}
		}
		return attrs, link, nil
	}
	if err != nil {
		return none, nil, err
	}
	if !isCanonical(resolved) || !allowed.contains(resolved) {
		return none, nil, outside
	}
	if link.Target, err = readlink(ctx, fs, candidate); err != nil {
		return none, nil, err
	}
	target, err := fs.Stat(ctx, resolved)
	if mustAbort(ctx, err) {
		return none, nil, err
	}
	link.TargetType = optional(entryType(target.Type), err == nil)
	return attrs, link, nil
}

// statCandidate resolves the parent directory of parsed. It returns the path to inspect, and the
// directories that it must not lead out of.
func (p *Project) statCandidate(ctx context.Context, s backend.Session, parsed string) (string, scope, error) {
	dir, name := path.Dir(parsed), path.Base(parsed)
	if !path.IsAbs(parsed) {
		parent, err := resolveReadPath(ctx, s, dir, p.settings)
		return path.Join(parent, name), scope{roots: []string{s.Root()}}, err
	}
	allowed, err := allowlist(ctx, s, p.settings, p.settings.AllReadRoots())
	if err != nil {
		return "", scope{}, err
	}
	parent, err := s.FS().Realpath(ctx, dir)
	if err != nil {
		return "", scope{}, err
	}
	if !isCanonical(parent) {
		return "", scope{}, errs.New(errs.PathOutsideRoot, "Path resolved to an invalid target")
	}
	if allowed.contains(parent) {
		return path.Join(parent, name), allowed, nil
	}
	// The path may still be allowed, for example if it is one of the roots itself.
	resolved, err := resolveReadPath(ctx, s, parsed, p.settings)
	return resolved, allowed, err
}

// readlink returns nil if the server cannot tell the target.
func readlink(ctx context.Context, fs backend.FileSystem, link string) (*string, error) {
	target, err := fs.Readlink(ctx, link)
	if mustAbort(ctx, err) {
		return nil, err
	}
	return optional(target, err == nil), nil
}

// fileProbe is what takes a command on the target to find out.
type fileProbe struct {
	user, group *string
	sha256      *string
}

// probeFile looks up owner names and the digest with at most one command. Only the digest is essential:
// if the command fails, the file is read instead, and unknown names stay nil.
func (p *Project) probeFile(ctx context.Context, s backend.Session, resolved string, attrs backend.FileAttrs, withSHA256 bool) (out fileProbe, err error) {
	cache := p.ownersOf(s.Conn())
	var askUser, askGroup *uint32
	out.user, askUser = cache.users.lookup(optional(attrs.UID, attrs.HasUID), optional(attrs.User, attrs.HasUser && attrs.User != ""))
	out.group, askGroup = cache.groups.lookup(optional(attrs.GID, attrs.HasGID), optional(attrs.Group, attrs.HasGroup && attrs.Group != ""))
	if askUser == nil && askGroup == nil && !withSHA256 {
		return out, nil
	}
	command := buildStatProbe(resolved, s.Conn().EnvInfo().CleanPath, withSHA256, askUser, askGroup)
	done, err := s.Conn().Run(ctx, command, nil)
	if mustAbort(ctx, err) {
		return out, err
	}
	if err == nil && done.ExitStatus != nil && *done.ExitStatus == 0 {
		answer := parseStatProbe(decodeLossy(done.Stdout), withSHA256)
		out.sha256 = answer.sha256
		if answer.consistent {
			if askUser != nil && answer.userSeen {
				out.user = answer.user
				cache.users.put(*askUser, answer.user)
			}
			if askGroup != nil && answer.groupSeen {
				out.group = answer.group
				cache.groups.put(*askGroup, answer.group)
			}
		}
	}
	if !withSHA256 {
		out.sha256 = nil
	} else if out.sha256 == nil {
		digest, err := hashFile(ctx, s.FS(), resolved)
		if err != nil {
			return out, err
		}
		out.sha256 = &digest
	}
	return out, nil
}

// buildStatProbe returns the command that prints the names of the given IDs and the digest of a file.
func buildStatProbe(resolved, cleanPath string, withSHA256 bool, uid, gid *uint32) string {
	script, args := "remote_owner.sh", []string(nil)
	if withSHA256 {
		script, args = "remote_sha256.sh", []string{resolved}
	}
	if uid != nil || gid != nil {
		if withSHA256 {
			script = "remote_stat_sha256_owner.sh"
		}
		for _, id := range []*uint32{uid, gid} {
			arg := ""
			if id != nil {
				arg = strconv.FormatUint(uint64(*id), 10)
			}
			args = append(args, arg)
		}
	}
	return pathPrefix(cleanPath) + "/bin/sh -c " + pytext.ShellQuote(embedassets.MustScript(script)) + " _ " + pytext.ShellJoin(args)
}

type statAnswer struct {
	user, group         *string // nil if the target has no name for the ID.
	userSeen, groupSeen bool
	// consistent is false if the output has more owner lines than the probe prints.
	consistent bool
	sha256     *string
}

var sha256RE = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

// parseStatProbe reads owner lines followed by the digest line. A user or group name can contain a line
// break on a broken host, so repeated owner lines and any after the digest make all names untrustworthy.
func parseStatProbe(output string, withSHA256 bool) (out statAnswer) {
	out.consistent = true
	owner := func(name string, value **string, seen *bool) {
		if *seen || out.sha256 != nil {
			out.consistent = false
			return
		}
		*value, *seen = optional(name, name != ""), true
	}
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimRight(line, "\r")
		if name, ok := strings.CutPrefix(line, "GH_USER="); ok {
			owner(name, &out.user, &out.userSeen)
		} else if name, ok := strings.CutPrefix(line, "GH_GROUP="); ok {
			owner(name, &out.group, &out.groupSeen)
		} else if withSHA256 && out.sha256 == nil {
			// sha256sum starts the line with a backslash if it had to escape the file name.
			fields := strings.Fields(strings.TrimLeft(pytext.Strip(line), `\`))
			if len(fields) > 0 && sha256RE.MatchString(fields[0]) {
				digest := strings.ToLower(fields[0])
				out.sha256 = &digest
			}
		}
	}
	return out
}

// hashFile reads the whole file to compute its digest.
func hashFile(ctx context.Context, fs backend.FileSystem, resolved string) (string, error) {
	return withFile(ctx, fs, resolved, func(file backend.File) (string, error) {
		digest := sha256.New()
		if _, err := io.CopyBuffer(digest, file, make([]byte, fileChunkSize)); err != nil {
			return "", err
		}
		return hex.EncodeToString(digest.Sum(nil)), nil
	})
}

func decodeLossy(data []byte) string {
	var dec UTF8Decoder
	return dec.Decode(data) + dec.Flush()
}

// ownerCache holds the names of users and groups on one connection.
type ownerCache struct{ users, groups nameCache }

// ownersOf returns the cache of a connection. Only the latest connection has one, because older ones are
// about to be closed.
func (p *Project) ownersOf(conn backend.Connection) *ownerCache {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.owners == nil || p.ownerConn != conn {
		p.ownerConn, p.owners = conn, &ownerCache{}
	}
	return p.owners
}

// nameCache maps IDs to names and forgets the oldest ones. A nil name means that the ID has none.
type nameCache struct {
	mu    sync.Mutex
	names map[uint32]*string
	order []uint32 // Oldest first.
}

// lookup returns the name of id and, only if it is unknown yet, the ID to ask the target for. A name that
// the server reported itself takes precedence and is remembered.
func (c *nameCache) lookup(id *uint32, reported *string) (name *string, ask *uint32) {
	if id == nil {
		return reported, nil
	}
	if reported != nil {
		c.put(*id, reported)
		return reported, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	name, known := c.names[*id]
	if !known {
		return nil, id
	}
	return name, nil
}

func (c *nameCache) put(id uint32, name *string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.names == nil {
		c.names = map[uint32]*string{}
	}
	if _, known := c.names[id]; known {
		c.order = slices.DeleteFunc(c.order, func(other uint32) bool { return other == id })
	} else if len(c.order) >= ownerCacheLimit {
		delete(c.names, c.order[0])
		c.order = slices.Delete(c.order, 0, 1)
	}
	c.names[id], c.order = name, append(c.order, id)
}
