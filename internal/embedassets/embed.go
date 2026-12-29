// Package embedassets embeds zero-deploy remote Python helpers and managed project/skill templates.
package embedassets

import "embed"

// Templates embeds all managed Skill and init templates, including dotfiles such as .ghosthand.env.example.
//
//go:embed all:templates
var Templates embed.FS

// Scripts embeds the zero-deploy remote Linux/WSL Python 3.9+ helper scripts.
//
//go:embed scripts/*.py
var Scripts embed.FS
