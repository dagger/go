package main

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
)

func report(events ...event) io.Reader {
	var b strings.Builder
	e := json.NewEncoder(&b)
	for _, v := range events {
		if err := e.Encode(v); err != nil {
			panic(err)
		}
	}
	return strings.NewReader(b.String())
}

func TestSummarizeAttribution(t *testing.T) {
	selected := []selection{{"example.com/p", []string{"TestOK", "TestBad"}}, {"example.com/q", []string{"TestOther"}}}
	base := []event{
		{Action: "pass", Package: "example.com/p", Test: "TestOK"},
		{Action: "pass", Package: "example.com/q", Test: "TestOther"},
		{Action: "pass", Package: "example.com/q"},
	}
	for _, tc := range []struct {
		name   string
		events []event
		want   map[check]string // Empty means pass; otherwise the error must contain this text.
	}{
		{"named failure with child diagnostics", []event{
			{Action: "output", Package: "example.com/p", Test: "TestBad/child", Output: "child assertion"},
			{Action: "fail", Package: "example.com/p", Test: "TestBad"},
			{Action: "fail", Package: "example.com/p"},
		}, map[check]string{{"example.com/p", "TestOK"}: "", {"example.com/p", "TestBad"}: "child assertion", {"example.com/q", "TestOther"}: ""}},
		{"undiscovered failure", []event{
			{Action: "fail", Package: "example.com/p", Test: "TestHidden"},
			{Action: "fail", Package: "example.com/p"},
		}, map[check]string{{"example.com/p", "TestOK"}: "outside a selected test check", {"example.com/q", "TestOther"}: ""}},
		{"teardown", []event{
			{Action: "pass", Package: "example.com/p", Test: "TestBad"},
			{Action: "fail", Package: "example.com/p"},
		}, map[check]string{{"example.com/p", "TestOK"}: "outside a selected test check", {"example.com/p", "TestBad"}: "outside a selected test check", {"example.com/q", "TestOther"}: ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := summarize(report(append(append([]event{}, base...), tc.events...)...), selected, 1, strings.NewReader(""))
			if err != nil {
				t.Fatal(err)
			}
			for key, want := range tc.want {
				value, ok := got[key]
				if !ok || (want == "" && value != "") || (want != "" && !strings.Contains(value, want)) {
					t.Errorf("%v: got %q, want %q", key, value, want)
				}
			}
		})
	}
}

// A selected test with no events in a package that failed by a named test,
// as -failfast leaves the tests after the first failure, did not run. One that
// started and never finished has no result either.
func TestAbsentAndInterruptedTests(t *testing.T) {
	selected := []selection{{"example.com/p", []string{"TestBad", "TestAfterFailure", "TestInterrupted", "TestOK"}}}
	got, err := summarize(report(
		event{Action: "pass", Package: "example.com/p", Test: "TestOK"},
		event{Action: "fail", Package: "example.com/p", Test: "TestBad"},
		event{Action: "run", Package: "example.com/p", Test: "TestInterrupted"},
		event{Action: "fail", Package: "example.com/p"},
	), selected, 1, strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"TestBad":          "TestBad failed",
		"TestAfterFailure": "TestAfterFailure did not run: go test failed example.com/p without running it",
		"TestInterrupted":  "no successful result for TestInterrupted",
		"TestOK":           "",
	} {
		message, ok := got[check{"example.com/p", name}]
		if !ok || (want == "" && message != "") || (want != "" && !strings.Contains(message, want)) {
			t.Errorf("%s: got %q, want %q", name, message, want)
		}
	}
}

// A passing package does not pass a selected test it never ran, such as one in
// a file a build constraint excludes.
func TestSelectedTestThatNeverRan(t *testing.T) {
	selected := []selection{{"example.com/p", []string{"TestRan", "TestExcluded"}}}
	got, err := summarize(report(
		event{Action: "pass", Package: "example.com/p", Test: "TestRan"},
		event{Action: "pass", Package: "example.com/p"},
	), selected, 0, strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	if message := got[check{"example.com/p", "TestRan"}]; message != "" {
		t.Errorf("TestRan: %q, want a pass", message)
	}
	if message := got[check{"example.com/p", "TestExcluded"}]; !strings.Contains(message, "TestExcluded did not run") {
		t.Errorf("TestExcluded: %q, want it reported as not run", message)
	}
}

// With -failfast, go test starts no further package once one fails, and a
// package it never started has no events at all. Its selected tests did not run.
func TestPackageNeverStarted(t *testing.T) {
	selected := []selection{{"example.com/p", []string{"TestBad"}}, {"example.com/q", []string{"TestLater"}}}
	got, err := summarize(report(
		event{Action: "fail", Package: "example.com/p", Test: "TestBad"},
		event{Action: "fail", Package: "example.com/p"},
	), selected, 1, strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	if message := got[check{"example.com/q", "TestLater"}]; !strings.Contains(message, "TestLater did not run: go test stopped before starting example.com/q, after a failure") {
		t.Errorf("TestLater: %q, want it reported as not run", message)
	}
}

func TestLargeReportAndBoundedDiagnostics(t *testing.T) {
	// Over 128 MiB in total, with bounded reader and per-check memory.
	chunk, err := json.Marshal(event{Action: "output", Package: "example.com/p", Test: "TestBig/child", Output: strings.Repeat("x", 4096)})
	if err != nil {
		t.Fatal(err)
	}
	chunk = append(chunk, '\n')
	for _, action := range []string{"pass", "fail"} {
		t.Run(action, func(t *testing.T) {
			input := io.MultiReader(
				&repeatedReader{chunk: chunk, remaining: int64(len(chunk)) * (33 << 10)},
				report(
					event{Action: "output", Package: "example.com/p", Test: "TestBig/child", Output: "final assertion"},
					event{Action: action, Package: "example.com/p", Test: "TestBig"},
					event{Action: action, Package: "example.com/p"},
				),
			)
			exitCode := 0
			if action == "fail" {
				exitCode = 1
			}
			got, err := summarize(input, []selection{{"example.com/p", []string{"TestBig"}}}, exitCode, strings.NewReader(strings.Repeat("e", 4*diagnosticLimit)))
			if err != nil {
				t.Fatal(err)
			}
			message := got[check{"example.com/p", "TestBig"}]
			if action == "pass" {
				if message != "" {
					t.Fatalf("large passing report failed: %s", message)
				}
			} else if !strings.Contains(message, "final assertion") || !strings.Contains(message, "earlier output omitted") || len(message) > 3*diagnosticLimit {
				t.Fatalf("diagnostics were lost or unbounded: length %d", len(message))
			}
		})
	}
}

type repeatedReader struct {
	chunk     []byte
	offset    int
	remaining int64
}

func (r *repeatedReader) Read(p []byte) (int, error) {
	if r.remaining == 0 {
		return 0, io.EOF
	}
	n := min(len(p), len(r.chunk)-r.offset, int(r.remaining))
	copy(p, r.chunk[r.offset:r.offset+n])
	r.offset = (r.offset + n) % len(r.chunk)
	r.remaining -= int64(n)
	return n, nil
}

// A package whose test binary exits 0 without printing PASS and without
// running a test passes its selected tests, as go test passes the package, as
// one does whose TestMain skips it without calling m.Run. Every other test that
// did not run fails.
func TestExitWithoutPass(t *testing.T) {
	// What otelgotest reports for a binary that exits 0 without printing PASS,
	// and for one whose m.Run found no test to run: it prints PASS, with the
	// warning unless -bench or -fuzz is set.
	exited := []event{
		{Action: "start", Package: "example.com/p"},
		{Action: "output", Package: "example.com/p", Output: "ok  \texample.com/p\t0.001s\n"},
		{Action: "pass", Package: "example.com/p"},
	}
	foundNone := []event{
		{Action: "start", Package: "example.com/p"},
		{Action: "output", Package: "example.com/p", Output: "testing: warning: no tests to run\n"},
		{Action: "output", Package: "example.com/p", Output: "PASS\n"},
		{Action: "output", Package: "example.com/p", Output: "ok  \texample.com/p\t0.001s [no tests to run]\n"},
		{Action: "pass", Package: "example.com/p"},
	}
	foundNoneUnderBench := []event{
		{Action: "start", Package: "example.com/p"},
		{Action: "output", Package: "example.com/p", Output: "PASS\n"},
		{Action: "output", Package: "example.com/p", Output: "ok  \texample.com/p\t0.001s\n"},
		{Action: "pass", Package: "example.com/p"},
	}
	for _, tc := range []struct {
		name     string
		events   []event
		exitCode int
		want     string // Empty means pass; otherwise the error must contain this text.
	}{
		{"exit without PASS", exited, 0, ""},
		// m.Run returns without output under -list, as the binary does that
		// exits without it.
		{"m.Run under -list", exited, 0, ""},
		{"m.Run found none", foundNone, 0, "TestA did not run"},
		{"m.Run found none under -bench", foundNoneUnderBench, 0, "TestA did not run"},
		{"a listed test ran", append([]event{{Action: "pass", Package: "example.com/p", Test: "TestB"}}, exited...), 0, "TestA did not run"},
		{"an unlisted test ran", append([]event{{Action: "pass", Package: "example.com/p", Test: "TestHidden"}}, exited...), 0, "TestA did not run"},
		{"nonzero exit", []event{{Action: "fail", Package: "example.com/p"}}, 1, "package failed outside a selected test check"},
		{"nonzero exit without a failure", exited, 2, "shared test command failed"},
		// The report go.dang writes for a package with no test binary.
		{"no test binary", []event{{Action: "start", Package: "example.com/p"}, {Action: "skip", Package: "example.com/p"}}, 0, "TestA did not run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected := []selection{{Pkg: "example.com/p", Names: []string{"TestA", "TestB"}}}
			got, err := summarize(report(tc.events...), selected, tc.exitCode, strings.NewReader(""))
			if err != nil {
				t.Fatal(err)
			}
			message := got[check{"example.com/p", "TestA"}]
			if (tc.want == "" && message != "") || !strings.Contains(message, tc.want) {
				t.Errorf("TestA: got %q, want %q", message, tc.want)
			}
		})
	}
}

func TestMalformedReportAndCommandFailure(t *testing.T) {
	selected := []selection{{"example.com/p", []string{"TestOK"}}}
	if _, err := summarize(strings.NewReader("not JSON"), selected, 1, strings.NewReader("")); err == nil {
		t.Fatal("accepted malformed JSON")
	}
	got, err := summarize(report(event{Action: "pass", Package: "example.com/p", Test: "TestOK"}), selected, 1, strings.NewReader("wrapper failed"))
	if err != nil || !strings.Contains(got[check{"example.com/p", "TestOK"}], "wrapper failed") {
		t.Fatalf("lost command failure: %v %v", got, err)
	}
}
