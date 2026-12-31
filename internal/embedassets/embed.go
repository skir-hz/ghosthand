// Package embedassets embeds zero-deploy remote helper scripts and managed project/skill templates.
package embedassets

import "embed"

// Templates embeds all managed Skill and init templates, including dotfiles such as .ghosthand.env.example.
//
//go:embed all:templates
var Templates embed.FS

// Scripts embeds the zero-deploy remote scripts: Python 3.8+ helpers, POSIX sh snippets, and awk filters.
//
// Files are byte-exact copies of the Python baseline. Several sh snippets end with a significant space
// because callers concatenate them, so never reformat them or append a trailing newline.
//
//go:embed scripts/*.py scripts/*.sh scripts/*.awk
var Scripts embed.FS

// MustScript returns the embedded remote script with the given file name, such as "wsl_fs.py".
// It panics on an unknown name because script names are compile-time constants.
func MustScript(name string) string {
	data, err := Scripts.ReadFile("scripts/" + name)
	if err != nil {
		panic(err)
	}
	return string(data)
}
