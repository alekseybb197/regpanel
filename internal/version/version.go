// Package version — сведения о сборке (заполняются через -ldflags -X).
package version

import (
	"fmt"
	"runtime"
	"runtime/debug"
)

var (
	Version = "dev"
	Commit  = ""
	Date    = ""
)

// String — человекочитаемая строка версии.
func String() string {
	c := Commit
	if c == "" {
		if bi, ok := debug.ReadBuildInfo(); ok {
			for _, s := range bi.Settings {
				if s.Key == "vcs.revision" && len(s.Value) >= 12 {
					c = s.Value[:12]
				}
			}
		}
	}
	return fmt.Sprintf("regpanel %s (commit %s, built %s, %s %s/%s)", Version, orDash(c), orDash(Date), runtime.Version(), runtime.GOOS, runtime.GOARCH)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
