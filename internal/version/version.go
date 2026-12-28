// Package version holds build information, set with -ldflags at build time.
package version

// Version is overridden at build time:
//
//	-ldflags "-X github.com/ricardo-duarte-av/vigilum-web/internal/version.Version=v1.2.3"
var Version = "dev"
