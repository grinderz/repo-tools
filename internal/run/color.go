package run

import (
	"sync/atomic"

	"github.com/grinderz/go-libs/libterm"
)

// The output speaks one visual language, the one a package manager taught
// everyone's eyes (yay/pacman):
//
//	::  bold cyan — a phase: a plan header, a flow step, a question
//	==> bold green — one project inside the batch
//	WARNING: / ERROR: — yellow and red, with the colon, always at the start
//	dim — hints, side notes and defaults; plain indented text for details
//
// One meaning per shape, the same shape in every command.

// colorEnabled is process-wide: it is decided once from the flags, the config
// and the terminal, and every printer in the batch obeys the same answer.
// Atomic only so that tests running in parallel can share it.
var colorEnabled atomic.Bool //nolint:gochecknoglobals // one terminal per process

// SetColor fixes whether output is coloured.
func SetColor(on bool) { colorEnabled.Store(on) }

// ColorEnabled reports the decision, for callers that pass it on to git.
func ColorEnabled() bool { return colorEnabled.Load() }

// AutoColor is the default: colour when a terminal is attached and nobody
// opted out through the usual environment variables.
func AutoColor() bool { return libterm.AutoColor() }

func style() libterm.Style { return libterm.New(ColorEnabled()) }

// Warn is the warning label: always yellow, always with the colon.
func Warn() string { return Yellow("WARNING:") }

// Fail is the error label, the same rule in red.
func Fail() string { return Red("ERROR:") }

// Marker is the phase mark every header and question starts with.
func Marker() string { return Bold(Cyan("::")) }

// Arrow is the mark a project line inside a batch starts with.
func Arrow() string { return Bold(Green("==>")) }

// Change is a version moving from one value to another, painted the way
// yay shows an upgrade: the part the two share as it is, what goes red,
// what comes green, so the eye lands on the digits that differ.
func Change(from, want string) string {
	if from == want {
		return from + " -> " + want
	}

	same := 0
	for same < len(from) && same < len(want) && from[same] == want[same] {
		same++
	}

	// Back up to a boundary, so 1.25.9 -> 1.26.0 paints 25.9 and 26.0,
	// not 5.9 and 6.0.
	for same > 0 && isVersionChar(from[same-1]) {
		same--
	}

	return from[:same] + Red(from[same:]) + " -> " + want[:same] + Green(want[same:])
}

// isVersionChar says whether a byte is inside a version component rather
// than between two.
func isVersionChar(c byte) bool {
	return c != '.' && c != '-' && c != '+' && c != '_' && c != '/'
}

func Bold(text string) string   { return style().Bold(text) }
func Dim(text string) string    { return style().Dim(text) }
func Red(text string) string    { return style().Red(text) }
func Green(text string) string  { return style().Green(text) }
func Yellow(text string) string { return style().Yellow(text) }
func Cyan(text string) string   { return style().Cyan(text) }
