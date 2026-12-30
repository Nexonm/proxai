package main

import "os"

// ANSI colors are off when stdout is not a terminal (pipe, file, -json) or
// NO_COLOR / TERM=dumb is set.
var colorOn = func() bool {
	fi, err := os.Stdout.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0 &&
		os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
}()

func paint(code string) func(string) string {
	return func(s string) string {
		if !colorOn {
			return s
		}
		return "\033[" + code + "m" + s + "\033[0m"
	}
}

var (
	green  = paint("32")
	red    = paint("31")
	yellow = paint("33")
	cyan   = paint("36")
	dim    = paint("2")
	bold   = paint("1")
)

func mark(ok bool) string {
	if ok {
		return green("✓")
	}
	return red("✗")
}

// stateColor paints a status word: running green, partial yellow, the rest red.
func stateColor(state string) func(string) string {
	switch state {
	case "running":
		return green
	case "partial", "starting":
		return yellow
	}
	return red
}
