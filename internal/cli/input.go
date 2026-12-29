package cli

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/skir-hz/ghosthand/internal/pytext"
)

var utf8BOM = []byte("\xef\xbb\xbf")

// readStdin reads all of stdin but gives up when the command is interrupted.
func (a *app) readStdin() ([]byte, error) {
	type outcome struct {
		data []byte
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		data, err := io.ReadAll(a.stdin)
		done <- outcome{data, err}
	}()
	select {
	case got := <-done:
		if got.err != nil {
			return nil, invalidf("Cannot read stdin: %v", got.err)
		}
		return got.data, nil
	case <-a.ctx.Done():
		return nil, a.ctx.Err()
	}
}

// decodeText validates UTF-8. stripBOM removes one leading byte order mark, which PowerShell and
// Windows editors add.
func decodeText(data []byte, stripBOM bool) (string, bool) {
	if stripBOM {
		data = bytes.TrimPrefix(data, utf8BOM)
	}
	return string(data), utf8.Valid(data)
}

func (a *app) stdinText() (string, error) {
	data, err := a.readStdin()
	if err != nil {
		return "", err
	}
	text, ok := decodeText(data, true)
	if !ok {
		return "", invalidf("stdin must be UTF-8 text")
	}
	return text, nil
}

var base64Layout = strings.NewReplacer(" ", "", "\t", "", "\r", "", "\n", "")

func decodeBase64Text(raw, source string, stripBOM bool) (string, error) {
	if strings.ContainsFunc(raw, func(r rune) bool { return r >= utf8.RuneSelf }) {
		return "", invalidf("%s must be ASCII Base64", source)
	}
	data, err := base64.StdEncoding.DecodeString(base64Layout.Replace(raw))
	if err != nil {
		return "", invalidf("%s must be valid Base64", source)
	}
	text, ok := decodeText(data, stripBOM)
	if !ok {
		return "", invalidf("%s must decode to valid UTF-8 text", source)
	}
	return text, nil
}

// stdinBase64 tolerates a BOM before the ASCII payload; stripBOM concerns the decoded text, where a
// BOM is only layout for commands and edits but real content for files.
func (a *app) stdinBase64(stripBOM bool) (string, error) {
	data, err := a.readStdin()
	if err != nil {
		return "", err
	}
	return decodeBase64Text(string(bytes.TrimPrefix(data, utf8BOM)), "stdin", stripBOM)
}

func readLocalText(path string, stripBOM bool) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if pathErr := (*os.PathError)(nil); errors.As(err, &pathErr) {
			err = pathErr.Err
		}
		return "", invalidf("Cannot read local file %s: %v", path, err)
	}
	text, ok := decodeText(data, stripBOM)
	if !ok {
		return "", invalidf("Local file %s must be UTF-8 text", path)
	}
	return text, nil
}

// commandInput holds the mutually exclusive ways to supply a remote command.
type commandInput struct {
	stdin, stdinB64, argv, shell bool
	commandB64, fromFile         optString
	cwd                          string
}

var commandInputModes = []string{"stdin", "stdin-b64", "command-b64", "from-file", "argv", "shell"}

func normalizeCRLF(text string, err error) (string, error) {
	// PowerShell ends piped lines with CRLF; a trailing CR breaks POSIX shell parsing.
	return strings.ReplaceAll(text, "\r\n", "\n"), err
}

func (a *app) commandText(input *commandInput, w words, isExec bool) (string, error) {
	given := len(w.list) > 0 || w.dash
	if isExec && (input.stdin || input.stdinB64) && given {
		return "", invalidf("--stdin/--stdin-b64 supplies the shell command itself and cannot be combined with command arguments; " +
			"to pipe stdin data into a command, use --input-stdin or --input-stdin-b64 " +
			"(e.g. `... | ghosthand exec --input-stdin-b64 -- python3 -`)")
	}
	hasSource := input.stdin || input.stdinB64 || input.commandB64.isSet() || input.fromFile.isSet()
	if hasSource && given || !hasSource && len(w.list) == 0 {
		return "", invalidf("Provide the shell command either as arguments, via --stdin/--stdin-b64, " +
			"via --command-b64, or via --from-file")
	}
	switch {
	case input.stdin:
		return normalizeCRLF(a.stdinText())
	case input.stdinB64:
		return normalizeCRLF(a.stdinBase64(true))
	case input.commandB64.isSet():
		return normalizeCRLF(decodeBase64Text(*input.commandB64.value, "--command-b64", true))
	case input.fromFile.isSet():
		return normalizeCRLF(readLocalText(*input.fromFile.value, true))
	case input.shell:
		return strings.Join(w.list, " "), nil
	case len(w.list) == 1 && !input.argv:
		return w.list[0], nil
	}
	return pytext.ShellJoin(w.list), nil
}
