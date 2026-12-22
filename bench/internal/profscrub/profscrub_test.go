package profscrub

import (
	"bytes"
	"testing"

	"github.com/google/pprof/profile"
)

func TestScrubKeepsSamplesAndDropsPaths(t *testing.T) {
	fn := &profile.Function{ID: 1, Name: "main.work", Filename: "example.com/m/main.go"}
	m := &profile.Mapping{
		ID: 1, Start: 0x1000, Limit: 0x2000,
		File:    `C:\Users\someone\repo\bin\server.exe`,
		BuildID: `C:\Users\someone\repo\bin\server.exe2026-01-01 00:00:00 +0000 UTC`,
	}
	loc := &profile.Location{ID: 1, Mapping: m, Address: 0x1100, Line: []profile.Line{{Function: fn, Line: 7}}}
	p := &profile.Profile{
		SampleType: []*profile.ValueType{{Type: "cpu", Unit: "nanoseconds"}},
		Sample:     []*profile.Sample{{Location: []*profile.Location{loc}, Value: []int64{42}}},
		Mapping:    []*profile.Mapping{m},
		Location:   []*profile.Location{loc},
		Function:   []*profile.Function{fn},
	}
	var in, out bytes.Buffer
	if err := p.Write(&in); err != nil {
		t.Fatal(err)
	}
	if err := Scrub(&in, &out); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out.Bytes(), []byte("someone")) {
		t.Fatal("scrubbed bytes still hold the path")
	}
	got, err := profile.Parse(&out)
	if err != nil {
		t.Fatal(err)
	}
	if f := got.Mapping[0].File; f != "server.exe" {
		t.Fatalf("mapping file = %q, want server.exe", f)
	}
	if got.Mapping[0].BuildID != "" {
		t.Fatalf("build ID = %q, want empty", got.Mapping[0].BuildID)
	}
	if len(got.Sample) != 1 || got.Sample[0].Value[0] != 42 || got.Sample[0].Location[0].Line[0].Function.Name != "main.work" {
		t.Fatal("samples changed")
	}
}
