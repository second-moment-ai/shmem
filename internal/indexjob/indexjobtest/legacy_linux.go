//go:build linux

package indexjobtest

import "github.com/second-moment-ai/shmem/internal/indexjob"

// legacyFiles is the systemd service and timer units, as the earlier
// version wrote them for the store at dbPath (absolute).
func legacyFiles(dbPath string) []string {
	service := "[Unit]\nDescription=shmem one-time index build\n\n[Service]\nType=oneshot\n" +
		`ExecStart="/usr/local/bin/shmem" "admin" "index-build" "--scheduled"` + "\n" +
		indexjob.EnvEntry("SHMEM_DB_PATH", dbPath)
	timer := "[Unit]\nDescription=shmem one-time index build, at night\n\n[Timer]\nOnCalendar=*-*-* 03:00:00\nPersistent=true\n\n[Install]\nWantedBy=timers.target\n"
	return []string{service, timer}
}
