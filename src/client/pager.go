package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"strings"

	"golang.org/x/term"
)

func shouldPageClientOutput(mode, format string, stdoutTerminal, stdinTerminal bool, terminal string, output []byte, rows int) bool {
	if !stdoutTerminal || mode == "never" {
		return false
	}
	if mode == "always" {
		return true
	}
	if mode != "auto" || format == "json" || !stdinTerminal || terminal == "dumb" || rows <= 0 {
		return false
	}
	return bytes.Count(output, []byte{'\n'}) > rows
}

func writeClientOutputWithPager(destination io.Writer, mode, format string, output []byte) error {
	stdout, ok := destination.(*os.File)
	stdoutTerminal := ok && stdout == os.Stdout && term.IsTerminal(int(os.Stdout.Fd()))
	stdinTerminal := term.IsTerminal(int(os.Stdin.Fd()))
	terminal := os.Getenv("TERM")
	rows := 0
	if stdoutTerminal {
		_, rows, _ = term.GetSize(int(os.Stdout.Fd()))
	}
	if !shouldPageClientOutput(mode, format, stdoutTerminal, stdinTerminal, terminal, output, rows) {
		_, err := destination.Write(output)
		return err
	}
	command, set := os.LookupEnv("PAGER")
	args := resolvePagerArgs(command, set, exec.LookPath)
	if len(args) == 0 {
		_, err := destination.Write(output)
		return err
	}
	process := exec.Command(args[0], args[1:]...)
	process.Stdin = bytes.NewReader(output)
	process.Stdout = destination
	process.Stderr = os.Stderr
	if filepathBase(args[0]) == "less" {
		if _, exists := os.LookupEnv("LESS"); !exists {
			process.Env = append(os.Environ(), "LESS=FRX")
		}
	}
	if err := process.Start(); err != nil {
		_, writeErr := destination.Write(output)
		return writeErr
	}
	_ = process.Wait()
	return nil
}

func resolvePagerArgs(pager string, pagerSet bool, lookPath func(string) (string, error)) []string {
	if pagerSet && pager != "" {
		return strings.Fields(pager)
	}
	if path, err := lookPath("less"); err == nil {
		return []string{path}
	}
	if path, err := lookPath("more"); err == nil {
		return []string{path}
	}
	return nil
}

func filepathBase(path string) string {
	path = strings.ReplaceAll(path, "\\", "/")
	if index := strings.LastIndexByte(path, '/'); index >= 0 {
		return path[index+1:]
	}
	return path
}
