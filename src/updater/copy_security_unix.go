//go:build !windows

package updater

func copyFileSecurity(string, string) error { return nil }
