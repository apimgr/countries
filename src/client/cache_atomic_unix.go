//go:build !windows

package main

import "os"

func replaceCacheEntry(source, destination string) error {
	return os.Rename(source, destination)
}
