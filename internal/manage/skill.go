package manage

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/skir-hz/ghosthand/internal/embedassets"
	"github.com/skir-hz/ghosthand/internal/errs"
)

// SkillState describes an installed Skill as a whole or one of its files.
type SkillState string

const (
	SkillNotInstalled SkillState = "not_installed"
	SkillUpToDate     SkillState = "up_to_date"
	SkillOutdated     SkillState = "outdated"
	SkillModified     SkillState = "modified"
	SkillSymlink      SkillState = "symlink"
	SkillConflict     SkillState = "conflict"

	// Results of an installation or removal.
	SkillInstalled SkillState = "installed"
	SkillUpdated   SkillState = "updated"
	SkillRemoved   SkillState = "removed"
)

const (
	skillFile     = "SKILL.md"
	referenceFile = "REFERENCE.md"
)

// skillFiles lists the managed files in the order in which they are written and reported.
var skillFiles = [...]string{skillFile, referenceFile}

// SkillFileStates holds the state per file. Next to a symlink or conflict, a file is only "installed" or
// "not_installed", because its content is not read then.
type SkillFileStates struct {
	Skill     SkillState `json:"SKILL.md"`
	Reference SkillState `json:"REFERENCE.md"`
}

// SkillReport is the result of the skill commands. Files is only set by SkillStatus.
type SkillReport struct {
	Path    string           `json:"path"`
	Status  SkillState       `json:"status"`
	Files   *SkillFileStates `json:"files,omitempty"`
	Message string           `json:"message"`
}

var managedMarkerRE = regexp.MustCompile(`^<!-- ghosthand-managed: sha256=([0-9a-f]{64}) -->$`)

// legacySkillSHA256s are the body digests of the official SKILL.md versions released before the marker
// existed. The list is closed: every later release writes the marker.
var legacySkillSHA256s = []string{
	"67906e67af95260ec3142350094fcbd83810f8ff7606a5384ff975ec5a63cc70",
	"b8dc68ea77be997e7ad529f4a586f7369c76442099ad62f8ccee4370dab898ea",
	"f5f919117446ea65142883ab0fda305b282fdfa0ba132428e96e835bc51e4bac",
	"9ea139e3166c4b7a06facc1ea7c9406964793760fd8bd4b8ade60237c0e46452",
	"53a6b00eea60c7036df8e6aafd097d441c92cfeb4b6fbdeb89e173c8fd80e490",
	"b76d2ff7d9b59048fa76a8c54ff0bdc97ad1520164ec69bb8edc10e3199f8569",
}

// GlobalSkillsDir is ~/.agents/skills.
func GlobalSkillsDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errs.New(errs.SkillIOError, "Cannot locate the home directory: "+err.Error())
	}
	return ProjectSkillsDir(home), nil
}

// ProjectSkillsDir is <project>/.agents/skills.
func ProjectSkillsDir(project string) string { return filepath.Join(project, ".agents", "skills") }

func skillTemplate(name string) string {
	data, err := embedassets.Templates.ReadFile("templates/skill/" + name)
	if err != nil {
		panic(err) // The names are constants and a test covers the embedded files.
	}
	return string(data)
}

func normalizeBody(text string) string {
	text = strings.ReplaceAll(strings.TrimPrefix(text, "\ufeff"), "\r\n", "\n")
	return strings.TrimRight(strings.ReplaceAll(text, "\r", "\n"), "\n")
}

// splitManaged returns the normalized body and the digest recorded in the trailing marker, if any.
func splitManaged(text string) (body, recorded string) {
	body = normalizeBody(text)
	head, last := "", body
	if i := strings.LastIndexByte(body, '\n'); i >= 0 {
		head, last = body[:i], body[i+1:]
	}
	if match := managedMarkerRE.FindStringSubmatch(last); match != nil {
		return strings.TrimRight(head, "\n"), match[1]
	}
	return body, ""
}

func sha256Text(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// renderManaged appends the marker that lets a later version recognize an unmodified copy.
func renderManaged(text string) []byte {
	body := normalizeBody(text)
	return fmt.Appendf(nil, "%s\n\n<!-- ghosthand-managed: sha256=%s -->\n", body, sha256Text(body))
}

func isLegacySkill(name, body string) bool {
	return name == skillFile && slices.Contains(legacySkillSHA256s, sha256Text(body))
}

// skillBundle is what the file system holds at <skillsDir>/ghosthand.
type skillBundle struct {
	dir string
	// linked is the first symlink among the managed paths. ghosthand never reads or writes through it.
	linked string
	// conflict explains why a managed path has the wrong type.
	conflict string
	// The arrays are indexed like skillFiles. texts is only filled without a symlink or conflict.
	states  [len(skillFiles)]SkillState
	present [len(skillFiles)]bool
	texts   [len(skillFiles)]string
}

func (b *skillBundle) path(i int) string { return filepath.Join(b.dir, skillFiles[i]) }

func inspectSkill(skillsDir string) (*skillBundle, error) {
	b := &skillBundle{dir: filepath.Join(skillsDir, "ghosthand")}
	if err := b.inspect(); err != nil {
		return nil, errs.New(errs.SkillIOError, fmt.Sprintf("Cannot inspect Skill at %s: %v", b.path(0), err))
	}
	return b, nil
}

func (b *skillBundle) inspect() error {
	info, err := lstat(b.dir)
	switch {
	case err != nil:
		return err
	case IsLink(b.dir, info):
		b.linked = b.dir
		b.states = [...]SkillState{SkillSymlink, SkillSymlink}
		return nil
	case info != nil && !info.IsDir():
		b.conflict = fmt.Sprintf("Refusing to manage Skill: %s exists and is not a directory", b.dir)
		b.states = [...]SkillState{SkillConflict, SkillConflict}
		return nil
	}
	for i := range skillFiles {
		info, err := lstat(b.path(i))
		switch {
		case err != nil:
			return err
		case info == nil:
			b.states[i] = SkillNotInstalled
		case IsLink(b.path(i), info):
			b.states[i] = SkillSymlink
			if b.linked == "" {
				b.linked = b.path(i)
			}
		case info.Mode().IsRegular():
			b.states[i], b.present[i] = SkillInstalled, true
		default:
			b.states[i] = SkillConflict
			if b.conflict == "" {
				kind := "not a regular file"
				if info.IsDir() {
					kind = "a directory"
				}
				b.conflict = fmt.Sprintf("Refusing to manage Skill: %s exists and is %s", b.path(i), kind)
			}
		}
	}
	if b.linked != "" || b.conflict != "" {
		return nil
	}
	for i, name := range skillFiles {
		if !b.present[i] {
			continue
		}
		data, err := os.ReadFile(b.path(i))
		if err != nil {
			return err
		}
		b.texts[i] = string(data)
		b.states[i] = contentState(name, b.texts[i])
	}
	return nil
}

// contentState compares one installed file with the embedded template of the same name.
func contentState(name, text string) SkillState {
	body, recorded := splitManaged(text)
	switch {
	case recorded != "" && sha256Text(body) != recorded:
		return SkillModified
	case body == normalizeBody(skillTemplate(name)):
		return SkillUpToDate
	case recorded != "" || isLegacySkill(name, body):
		return SkillOutdated
	}
	return SkillModified
}

func (b *skillBundle) state() SkillState {
	switch {
	case b.linked != "":
		return SkillSymlink
	case b.conflict != "":
		return SkillConflict
	case slices.Contains(b.states[:], SkillModified):
		return SkillModified
	case b.states == [...]SkillState{SkillNotInstalled, SkillNotInstalled}:
		return SkillNotInstalled
	case b.states == [...]SkillState{SkillUpToDate, SkillUpToDate}:
		return SkillUpToDate
	}
	return SkillOutdated
}

func (b *skillBundle) modifiedPaths() string {
	var paths []string
	for i, state := range b.states {
		if state == SkillModified {
			paths = append(paths, b.path(i))
		}
	}
	return strings.Join(paths, ", ")
}

// writable rejects symlinks and paths of the wrong type.
func (b *skillBundle) writable() error {
	if b.linked != "" {
		return errs.New(errs.SkillSymlink, "Refusing to modify symlink: "+b.linked)
	}
	if b.conflict != "" {
		return errs.New(errs.SkillConflict, b.conflict)
	}
	return nil
}

func (b *skillBundle) installable(force bool) error {
	if err := b.writable(); err != nil {
		return err
	}
	if b.state() == SkillModified && !force {
		return errs.New(errs.SkillConflict, b.modifiedPaths()+" was modified locally; pass --force to overwrite")
	}
	return nil
}

// SkillStatus compares the Skill below skillsDir with the embedded templates. Symlinks and conflicts are
// reported as a status, not as an error.
func SkillStatus(skillsDir string) (SkillReport, error) {
	b, err := inspectSkill(skillsDir)
	if err != nil {
		return SkillReport{}, err
	}
	path := b.path(0)
	report := SkillReport{Path: path, Status: b.state(), Files: &SkillFileStates{b.states[0], b.states[1]}}
	switch report.Status {
	case SkillSymlink:
		linked := b.linked
		if linked == b.dir {
			linked = path
		}
		report.Message = fmt.Sprintf("Warning: %s is (inside) a symlink; ghosthand will not manage it", linked)
	case SkillConflict:
		report.Message = b.conflict
	case SkillNotInstalled:
		report.Message = "Skill not installed: " + path
	case SkillModified:
		report.Message = fmt.Sprintf("Skill modified: %s (reinstall with --force)", b.modifiedPaths())
	case SkillUpToDate:
		report.Message = "Skill up to date: " + path
	default:
		report.Message = fmt.Sprintf("Skill outdated: %s (run `ghosthand skill install` to update)", path)
	}
	return report, nil
}

// SkillPreflightInstall returns the error that SkillInstall would return before writing anything.
func SkillPreflightInstall(skillsDir string, force bool) error {
	b, err := inspectSkill(skillsDir)
	if err != nil {
		return err
	}
	return b.installable(force)
}

// SkillInstall installs or updates the Skill below skillsDir. Locally modified files need force. The
// message warns if another copy exists below globalDir.
func SkillInstall(skillsDir, globalDir string, force bool) (SkillReport, error) {
	b, err := inspectSkill(skillsDir)
	if err != nil {
		return SkillReport{}, err
	}
	if err := b.installable(force); err != nil {
		return SkillReport{}, err
	}
	report := SkillReport{Path: b.path(0)}
	var writes []int
	verb := ""
	switch b.state() {
	case SkillUpToDate:
		report.Status, verb = SkillUpToDate, "up to date"
		for i, text := range b.texts { // Add the marker to matching files that lack it.
			if _, recorded := splitManaged(text); recorded == "" {
				writes = append(writes, i)
			}
		}
	case SkillNotInstalled:
		report.Status, verb, writes = SkillInstalled, "installed", []int{0, 1}
	default:
		report.Status, verb, writes = SkillUpdated, "updated", []int{0, 1}
	}
	if err := b.write(writes); err != nil {
		return SkillReport{}, err
	}
	report.Message = fmt.Sprintf("Skill %s: %s", verb, report.Path)
	if other := otherGlobalSkill(b.dir, globalDir); other != "" {
		report.Message += fmt.Sprintf("\nNote: a global ghosthand Skill also exists at %s; agents may load both.", other)
	}
	return report, nil
}

// otherGlobalSkill returns the SKILL.md path of an installed global Skill, unless it is the one in dir.
func otherGlobalSkill(dir, globalDir string) string {
	global := filepath.Join(globalDir, "ghosthand")
	if own, err := os.Stat(dir); err == nil {
		if info, err := os.Stat(global); err == nil && os.SameFile(own, info) {
			return ""
		}
	}
	for _, name := range skillFiles {
		if info, err := os.Stat(filepath.Join(global, name)); err == nil && info.Mode().IsRegular() {
			return filepath.Join(global, skillFile)
		}
	}
	return ""
}

// write replaces the files with the given indexes. If one fails, the earlier ones are restored.
func (b *skillBundle) write(indexes []int) error {
	if len(indexes) == 0 {
		return nil
	}
	_, statErr := os.Lstat(b.dir)
	var done []int
	err := os.MkdirAll(b.dir, 0o755)
	failed := b.path(indexes[0])
	for _, i := range indexes {
		if err != nil {
			break
		}
		failed = b.path(i)
		if err = writeFileAtomic(failed, renderManaged(skillTemplate(skillFiles[i]))); err == nil {
			done = append(done, i)
		}
	}
	if err == nil {
		return nil
	}
	for _, i := range slices.Backward(done) {
		var undo error
		if b.present[i] {
			undo = writeFileAtomic(b.path(i), []byte(b.texts[i]))
		} else {
			undo = os.Remove(b.path(i))
		}
		err = errors.Join(err, undo)
	}
	if errors.Is(statErr, fs.ErrNotExist) {
		_ = os.Remove(b.dir)
	}
	return errs.New(errs.SkillIOError, fmt.Sprintf("Cannot write Skill at %s: %v", failed, err))
}

// SkillUninstall removes SKILL.md, even if modified, and a REFERENCE.md known to come from ghosthand. The
// directory is only removed once it is empty, so files of the user survive.
func SkillUninstall(skillsDir string) (SkillReport, error) {
	b, err := inspectSkill(skillsDir)
	if err != nil {
		return SkillReport{}, err
	}
	if err := b.writable(); err != nil {
		return SkillReport{}, err
	}
	report := SkillReport{Path: b.path(0), Status: SkillNotInstalled, Message: "Skill not installed: " + b.path(0)}
	kept := ""
	for i, name := range skillFiles {
		if !b.present[i] {
			continue
		}
		body, recorded := splitManaged(b.texts[i])
		if name != skillFile && recorded == "" && body != normalizeBody(skillTemplate(name)) {
			kept = fmt.Sprintf(" (kept unmanaged %s)", b.path(i))
			continue
		}
		if err := retryBusy(func() error { return os.Remove(b.path(i)) }); err != nil {
			return SkillReport{}, errs.New(errs.SkillIOError, fmt.Sprintf("Cannot remove Skill at %s: %v", b.path(i), err))
		}
		report.Status, report.Message = SkillRemoved, "Skill removed: "+b.path(0)
	}
	_ = os.Remove(b.dir) // Fails if other files are left.
	report.Message += kept
	return report, nil
}
