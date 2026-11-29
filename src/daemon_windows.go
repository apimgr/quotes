//go:build windows

package main

func daemonizeProcess([]string) (bool, error) { return false, nil }
