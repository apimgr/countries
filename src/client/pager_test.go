package main

import (
	"errors"
	"reflect"
	"testing"
)

func TestShouldPageClientOutput(t *testing.T) {
	longOutput := []byte("one\ntwo\nthree\n")
	for _, test := range []struct {
		name           string
		mode           string
		format         string
		stdoutTerminal bool
		stdinTerminal  bool
		term           string
		output         []byte
		rows           int
		want           bool
	}{
		{name: "auto long table", mode: "auto", format: "table", stdoutTerminal: true, stdinTerminal: true, term: "xterm", output: longOutput, rows: 2, want: true},
		{name: "auto short table", mode: "auto", format: "table", stdoutTerminal: true, stdinTerminal: true, term: "xterm", output: longOutput, rows: 3},
		{name: "auto JSON", mode: "auto", format: "json", stdoutTerminal: true, stdinTerminal: true, term: "xterm", output: longOutput, rows: 2},
		{name: "auto requires stdin terminal", mode: "auto", format: "plain", stdoutTerminal: true, term: "xterm", output: longOutput, rows: 2},
		{name: "dumb terminal", mode: "auto", format: "plain", stdoutTerminal: true, stdinTerminal: true, term: "dumb", output: longOutput, rows: 2},
		{name: "always still requires terminal output", mode: "always", format: "json", stdinTerminal: true, output: longOutput, rows: 2},
		{name: "always", mode: "always", format: "json", stdoutTerminal: true, output: longOutput, rows: 2, want: true},
		{name: "never", mode: "never", format: "table", stdoutTerminal: true, stdinTerminal: true, term: "xterm", output: longOutput, rows: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := shouldPageClientOutput(test.mode, test.format, test.stdoutTerminal, test.stdinTerminal, test.term, test.output, test.rows); got != test.want {
				t.Fatalf("shouldPageClientOutput() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestResolvePagerArgs(t *testing.T) {
	lookup := func(name string) (string, error) {
		if name == "less" {
			return "/usr/bin/less", nil
		}
		return "", errors.New("not found")
	}
	if got := resolvePagerArgs("custom --flag", true, lookup); !reflect.DeepEqual(got, []string{"custom", "--flag"}) {
		t.Fatalf("explicit PAGER args = %#v", got)
	}
	if got := resolvePagerArgs("   ", true, lookup); len(got) != 0 {
		t.Fatalf("whitespace-only PAGER args = %#v, want no command", got)
	}
	if got := resolvePagerArgs("", false, lookup); !reflect.DeepEqual(got, []string{"/usr/bin/less"}) {
		t.Fatalf("default pager args = %#v", got)
	}
}
