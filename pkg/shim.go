package graft

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	// shimmedCmd is what intercepts a local shell command and passes it and its arguments unchanged to graft.
	shimmedCmd = []byte(`#!/bin/sh
set -e
export PATH="$_GC_LOCAL_PATH"
graft run-shimmed-argv --pid="$GRAFT_SESSION" --cwd="$(pwd)" --cmd="$(basename -- "$0")" -- "$@"
`)

	// shimmedSudoCmd is like shimmedCmd but differs in that it's expected to always be called for all sudo commands
	// since we don't yet know if the sudo'd command in question is shimmed. If it isn't we call the command as is.
	// TODO(erd): Investigate whether sudoer profile configuration could replace this shim.
	shimmedSudoCmd = []byte(`#!/bin/sh
set -e
export PATH="$_GC_LOCAL_PATH"
if [ "$#" -lt 1 ]; then
	exec "$(basename -- "$0")"
fi

cmd="$(basename -- "$1")"
if [ -n "$_GC_SHIMS_PATH" ] && [ -f "$_GC_SHIMS_PATH/$cmd" ] && [ -x "$_GC_SHIMS_PATH/$cmd" ]; then
	shift
	graft run-shimmed-argv --pid="$GRAFT_SESSION" --cwd="$(pwd)" --sudo --cmd="$cmd" -- "$@"
else
	exec "$(basename -- "$0")" "$@"
fi
`)
)

// quoteArgumentsForRemoteShell returns the words that make a bash or zsh remote shell pass each of arguments
// to the command unchanged once the remote daemon joins them with single spaces. No word contains whitespace.
func quoteArgumentsForRemoteShell(arguments []string) []string {
	words := make([]string, 0, len(arguments))
	for _, argument := range arguments {
		words = append(words, quoteArgumentForRemoteShell(argument)...)
	}

	return words
}

// quoteArgumentForRemoteShell returns the words that, joined with single spaces, form one shell word for
// argument. The shell word single-quotes argument, writes quotes and backslashes as backslash escapes
// outside the single quotes, and writes every whitespace character other than a space and every byte that
// is not valid UTF-8 as $'\xNN' byte escapes, one $'...' per run of such characters. Splitting it at its
// spaces then leaves no whitespace in any word, and every word is valid UTF-8 as the protobuf string fields
// that carry it require. Keeping backslashes out of the single quotes stops shells such as fish, which
// treat a backslash inside single quotes as an escape, from reading past the closing quote.
func quoteArgumentForRemoteShell(argument string) []string {
	var shellWord strings.Builder

	shellWord.WriteByte('\'')

	inByteEscapes := false

	for index := 0; index < len(argument); {
		char, width := utf8.DecodeRuneInString(argument[index:])
		rawChar := argument[index : index+width]
		index += width

		if char == utf8.RuneError && width == 1 || char != ' ' && unicode.IsSpace(char) {
			if !inByteEscapes {
				shellWord.WriteString(`'$'`)

				inByteEscapes = true
			}

			for _, rawByte := range []byte(rawChar) {
				fmt.Fprintf(&shellWord, `\x%02x`, rawByte)
			}

			continue
		}

		if inByteEscapes {
			shellWord.WriteString(`''`)

			inByteEscapes = false
		}

		switch char {
		case '\'':
			shellWord.WriteString(`'\''`)
		case '\\':
			shellWord.WriteString(`'\\'`)
		default:
			shellWord.WriteString(rawChar)
		}
	}

	if inByteEscapes {
		shellWord.WriteString(`''`)
	}

	shellWord.WriteByte('\'')

	return strings.Split(shellWord.String(), " ")
}
