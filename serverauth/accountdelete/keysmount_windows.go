package accountdelete

// fileMountedApart: Windows has no single-file mounts to detect.
func fileMountedApart(string) (bool, error) { return false, nil }
