//go:build darwin

package indexjobtest

import "github.com/second-moment-ai/shmem/internal/indexjob"

// legacyFiles is the launchd agent's plist, as the earlier version wrote
// it for the store at dbPath (absolute).
func legacyFiles(dbPath string) []string {
	return []string{`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>ai.secondmoment.shmem.index-build</string>
	<key>ProgramArguments</key>
	<array>
		<string>/usr/local/bin/shmem</string>
		<string>admin</string>
		<string>index-build</string>
		<string>--scheduled</string>
	</array>
	<key>EnvironmentVariables</key>
	<dict>
` + indexjob.EnvEntry("SHMEM_DB_PATH", dbPath) + `	</dict>
	<key>StartCalendarInterval</key>
	<dict>
		<key>Hour</key>
		<integer>3</integer>
		<key>Minute</key>
		<integer>0</integer>
	</dict>
</dict>
</plist>
`}
}
