//go:build !darwin && !linux

package staleservers

import (
	"os"
	"time"
)

func installedAt(info os.FileInfo) time.Time { return info.ModTime() }
