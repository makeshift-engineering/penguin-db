// Package profscrub removes machine-specific details from saved pprof
// profiles before they are committed with benchmark results.
//
// Binaries built with -trimpath keep source paths relative, but the mapping
// table still names the executable by its absolute path. On Windows,
// runtime/pprof also sets each mapping's build ID to that path followed by
// the file's modification time and local time zone. Scrub keeps only the
// executable's base name and clears the build ID. Samples, functions and
// line numbers are unchanged, so go tool pprof reads the result as before.
package profscrub

import (
	"io"
	"os"
	"path"
	"strings"

	"github.com/google/pprof/profile"
)

// Scrub reads a profile from r and writes the scrubbed, gzipped profile to w.
func Scrub(r io.Reader, w io.Writer) error {
	p, err := profile.Parse(r)
	if err != nil {
		return err
	}
	ScrubProfile(p)
	return p.Write(w)
}

// ScrubProfile rewrites the mapping table of p in place.
func ScrubProfile(p *profile.Profile) {
	for _, m := range p.Mapping {
		m.File = path.Base(strings.ReplaceAll(m.File, `\`, "/"))
		m.BuildID = ""
	}
}

// File scrubs the profile stored at name, replacing it.
func File(name string) error {
	in, err := os.Open(name)
	if err != nil {
		return err
	}
	p, err := profile.Parse(in)
	_ = in.Close()
	if err != nil {
		return err
	}
	ScrubProfile(p)
	tmp := name + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if err := p.Write(out); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, name)
}
