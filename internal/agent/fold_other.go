//go:build !darwin

package agent

// foldVolumeName is s itself where volumes compare names byte for byte.
func foldVolumeName(s string) string { return s }
