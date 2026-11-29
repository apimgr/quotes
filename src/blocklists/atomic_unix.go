//go:build !windows

package blocklists

import "os"

func atomicReplace(source, destination string) error { return os.Rename(source, destination) }
