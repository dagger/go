package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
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

// failures is n failed tests, ranks 0 to n-1, each with the text.
func failures(n int, text string) []failedResult {
	failed := make([]failedResult, n)
	for i := range failed {
		failed[i] = failedResult{i, text}
	}
	return failed
}

func decodeReport(t *testing.T, out []byte) failedReport {
	t.Helper()
	var report failedReport
	if err := json.Unmarshal(out, &report); err != nil {
		t.Fatalf("report does not decode: %v\n%.200s", err, out)
	}
	return report
}

// A report that fits is the failures as they are.
func TestEncodeFailedWithinLimit(t *testing.T) {
	failed := []failedResult{{2, "TestC failed\nboom <&>"}, {7, "TestH failed"}}
	out := encodeFailed(9, failed, printLimit)
	report := decodeReport(t, out)
	if report.Tests != 9 || report.Count != 2 || report.Overflow || len(report.Failed) != 2 || report.Failed[0] != failed[0] || report.Failed[1] != failed[1] {
		t.Fatalf("report changed what failed: %s", out)
	}
	if bytes.Contains(out, []byte(`\u003c`)) {
		t.Fatalf("report escapes < and &, which grows a text six-fold: %s", out)
	}
}

// Texts that do not fit shrink until the report does, and every failed test
// stays in it, whichever the cut. 1,659 failures, as many tests as the largest
// package measured has, take 38 KiB for their ranks alone, and a cut text takes
// its prefix and a 36-byte note on top of that, so a text of any length
// does not fit for that many, where for 1,000 failures it does.
func TestEncodeFailedCutsTexts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failed    []failedResult
		wantTexts bool
	}{
		{"few long texts", failures(30, strings.Repeat("assertion failed: é\n", 4000)), true},
		{"1000 sharing a text of 200 bytes", failures(1000, strings.Repeat("y", 200)), true},
		{"1659 sharing a long text", failures(1659, strings.Repeat("x", 3*diagnosticLimit)), false},
		{"1659 sharing a text of 60 bytes", failures(1659, strings.Repeat("y", 60)), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := encodeFailed(len(tc.failed)+5, tc.failed, printLimit)
			if len(out) > printLimit {
				t.Fatalf("report is %d bytes, over the %d bound", len(out), printLimit)
			}
			report := decodeReport(t, out)
			if report.Overflow || report.Tests != len(tc.failed)+5 || report.Count != len(tc.failed) || len(report.Failed) != len(tc.failed) {
				t.Fatalf("report lost failed tests: tests %d count %d listed %d overflow %v", report.Tests, report.Count, len(report.Failed), report.Overflow)
			}
			texts := 0
			for i, f := range report.Failed {
				if f.Rank != tc.failed[i].Rank {
					t.Fatalf("failed test %d has rank %d, want %d", i, f.Rank, tc.failed[i].Rank)
				}
				if f.Text != "" {
					texts++
					if !utf8.ValidString(f.Text) {
						t.Fatalf("text of rank %d is cut inside a character", f.Rank)
					}
					if len(f.Text) < len(tc.failed[i].Text) && !strings.HasSuffix(f.Text, omitted) {
						t.Fatalf("text of rank %d is cut with no note", f.Rank)
					}
				}
			}
			if (texts > 0) != tc.wantTexts {
				t.Fatalf("%d of %d texts kept, want some: %v", texts, len(report.Failed), tc.wantTexts)
			}
		})
	}
}

// The texts of thousands of failed tests add up to more than a process should
// hold twice, and the report of them is built without encoding them: a shared
// 96 KiB diagnostic of control bytes, which JSON writes six times as long,
// for 1,000 failed tests, and the same for 4,500, which overflow, are reported
// for a few megabytes of allocation, not a few hundred.
func TestEncodeFailedLargeSharedText(t *testing.T) {
	text := strings.Repeat("\x01", 3*diagnosticLimit)
	for _, tc := range []struct {
		name     string
		n        int
		overflow bool
	}{{"1000 tests", 1000, false}, {"4500 tests", 4500, true}} {
		t.Run(tc.name, func(t *testing.T) {
			failed := failures(tc.n, text)
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			out := encodeFailed(tc.n, failed, printLimit)
			runtime.ReadMemStats(&after)
			const budget = 16 << 20
			if allocated := after.TotalAlloc - before.TotalAlloc; allocated > budget {
				t.Fatalf("encoding allocated %d MiB, want under %d MiB", allocated>>20, budget>>20)
			}
			report := decodeReport(t, out)
			if len(out) > printLimit || report.Overflow != tc.overflow || report.Count != tc.n || (!tc.overflow && len(report.Failed) != tc.n) {
				t.Fatalf("report of %d bytes, overflow %v, %d listed", len(out), report.Overflow, len(report.Failed))
			}
		})
	}
}

// The ranks themselves have a bound, a little under 3,900 failed tests: below
// it every failed test is listed, past it the report says so and lists none,
// which a reader must not take for a pass.
func TestEncodeFailedOverflow(t *testing.T) {
	report := decodeReport(t, encodeFailed(3800, failures(3800, "failed"), printLimit))
	if report.Overflow || len(report.Failed) != 3800 {
		t.Fatalf("3,800 failed tests: overflow %v, %d listed", report.Overflow, len(report.Failed))
	}
	report = decodeReport(t, encodeFailed(3900, failures(3900, "failed"), printLimit))
	if !report.Overflow || report.Count != 3900 || report.Tests != 3900 || len(report.Failed) != 0 {
		t.Fatalf("3,900 failed tests: %+v does not count them and list none", report)
	}
	if out := encodeFailed(500, failures(500, "failed"), 100); len(out) > 200 || !decodeReport(t, out).Overflow {
		t.Fatalf("overflow report is not small: %s", out)
	}
}

// With -print-failed the report is on stdout and the status says whether a
// test failed; the result files are as without it.
func TestPrintFailed(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	selection := write("selection.json", `[{"pkg":"example.com/p","names":["TestB","TestA","TestC"]}]`)
	stderr := write("stderr", "")
	var events strings.Builder
	encoder := json.NewEncoder(&events)
	runReport := func(failing bool, flags ...string) (int, string, error) {
		events.Reset()
		for _, name := range []string{"TestA", "TestB", "TestC"} {
			action := "pass"
			if failing && name == "TestB" {
				if err := encoder.Encode(event{Action: "output", Package: "example.com/p", Test: name, Output: "B is broken"}); err != nil {
					t.Fatal(err)
				}
				action = "fail"
			}
			if err := encoder.Encode(event{Action: action, Package: "example.com/p", Test: name}); err != nil {
				t.Fatal(err)
			}
		}
		code := "0"
		if failing {
			code = "1"
			if err := encoder.Encode(event{Action: "fail", Package: "example.com/p"}); err != nil {
				t.Fatal(err)
			}
		} else if err := encoder.Encode(event{Action: "pass", Package: "example.com/p"}); err != nil {
			t.Fatal(err)
		}
		output := filepath.Join(dir, "results")
		if err := os.RemoveAll(output); err != nil {
			t.Fatal(err)
		}
		args := append([]string{
			"--report", write("report.json", events.String()), "--stderr", stderr, "--selection", selection,
			"--exit-code-file", write("code", code), "--output", output,
		}, flags...)
		var stdout bytes.Buffer
		status, err := run(args, &stdout)
		return status, stdout.String(), err
	}

	status, stdout, err := runReport(true, "--print-failed")
	report := decodeReport(t, []byte(stdout))
	// The ranks are those of the names in byte order: TestA 0, TestB 1, TestC 2.
	if err != nil || status != statusFailed || report.Tests != 3 || report.Count != 1 || len(report.Failed) != 1 || report.Failed[0].Rank != 1 || !strings.Contains(report.Failed[0].Text, "B is broken") {
		t.Fatalf("failing run: status %d, err %v, report %s", status, err, stdout)
	}
	for rank, want := range []string{"", "TestB failed", ""} {
		got, err := os.ReadFile(filepath.Join(dir, "results", "0", fmt.Sprint(rank)))
		if err != nil || (want == "" && len(got) != 0) || !strings.Contains(string(got), want) {
			t.Errorf("result %d: %q, %v, want %q", rank, got, err, want)
		}
	}

	status, stdout, err = runReport(false, "--print-failed")
	if report := decodeReport(t, []byte(stdout)); err != nil || status != statusPassed || report.Tests != 3 || report.Count != 0 || len(report.Failed) != 0 || report.Overflow {
		t.Fatalf("passing run: status %d, err %v, report %s", status, err, stdout)
	}

	status, stdout, err = runReport(true)
	if err != nil || status != statusPassed || stdout != "" {
		t.Fatalf("without -print-failed: status %d, err %v, stdout %q", status, err, stdout)
	}

	// A report that cannot be made is an error, whatever the tests did.
	status, err = run([]string{"--report", filepath.Join(dir, "none"), "--stderr", stderr, "--selection", selection, "--exit-code-file", filepath.Join(dir, "code"), "--output", dir, "--print-failed"}, io.Discard)
	if err == nil || status != statusError {
		t.Fatalf("missing report: status %d, err %v", status, err)
	}
}

// The results of a failed test exec are rebuilt from what it printed: each
// failed test has its own text, and a report that cannot be relied on fails
// every test, with the exit code and the stderr.
func TestResultsFromFailed(t *testing.T) {
	const pkg = "example.com/p"
	printed := func(r failedReport) []byte { return marshalReport(r) }
	unreadable := "the test exec exited 2, and go-test-report's report of the failed tests could not be read\nhelper stderr"
	for _, tc := range []struct {
		name    string
		printed []byte
		want    []string
	}{
		{"failed tests have their own texts", printed(failedReport{Tests: 4, Count: 2, Failed: []failedResult{{1, "TestB failed\nboom"}, {3, ""}}}),
			[]string{"", "TestB failed\nboom", "", "failed; the full output is in the test's log"}},
		{"no failed test", printed(failedReport{Tests: 4}), repeat(4, unreadable)},
		{"a failed test with no rank", []byte(`{"tests":4,"count":1,"overflow":false,"failed":[{"text":"TestB failed"}]}`), repeat(4, unreadable)},
		{"a null failed test", []byte(`{"tests":4,"count":1,"overflow":false,"failed":[null]}`), repeat(4, unreadable)},
		{"no list of failed tests", []byte(`{"tests":4,"count":1,"overflow":false}`), repeat(4, unreadable)},
		{"overflow of no failed test", printed(failedReport{Tests: 4, Overflow: true}), repeat(4, unreadable)},
		{"more failed tests than tests", printed(failedReport{Tests: 4, Count: 5, Overflow: true}), repeat(4, unreadable)},
		{"overflow", printed(failedReport{Tests: 4, Count: 4, Overflow: true}),
			repeat(4, "too many failed tests to report: 4 of the 4 tests of example.com/p failed (the test exec exited 2)")},
		{"nothing printed", nil, repeat(4, unreadable)},
		{"cut at its start", []byte(`ed":[{"rank":1,"text":"x"}]}`), repeat(4, unreadable)},
		{"cut at its end", []byte(`{"tests":4,"count":1,"overflow":false,"failed":[{"rank":1,"te`), repeat(4, unreadable)},
		{"not a report", []byte(`{}`), repeat(4, unreadable)},
		{"for other tests", printed(failedReport{Tests: 5, Count: 1, Failed: []failedResult{{1, "x"}}}), repeat(4, unreadable)},
		{"lists fewer failed tests than it counts", printed(failedReport{Tests: 4, Count: 2, Failed: []failedResult{{1, "x"}}}), repeat(4, unreadable)},
		{"a rank out of range", printed(failedReport{Tests: 4, Count: 1, Failed: []failedResult{{4, "x"}}}), repeat(4, unreadable)},
		{"a negative rank", printed(failedReport{Tests: 4, Count: 1, Failed: []failedResult{{-1, "x"}}}), repeat(4, unreadable)},
		{"a rank twice", printed(failedReport{Tests: 4, Count: 2, Failed: []failedResult{{1, "x"}, {1, "y"}}}), repeat(4, unreadable)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := resultsFromFailed(pkg, 4, tc.printed, 2, "helper stderr")
			if strings.Join(got, "\x00") != strings.Join(tc.want, "\x00") || len(got) != 4 {
				t.Fatalf("results %q, want %q", got, tc.want)
			}
		})
	}
}

func repeat(n int, text string) []string {
	texts := make([]string, n)
	for i := range texts {
		texts[i] = text
	}
	return texts
}

// With -from-failed the result files are those of the report that a failed
// exec printed, ranked as without it, whatever order the names are in.
func TestFromFailed(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	printed := marshalReport(failedReport{Tests: 3, Count: 1, Failed: []failedResult{{1, "TestB failed\nB is broken"}}})
	output := filepath.Join(dir, "results")
	status, err := run([]string{
		"--from-failed", write("printed.json", string(printed)), "--stderr", write("stderr", ""),
		"--selection", write("selection.json", `[{"pkg":"example.com/p","names":["TestB","TestA","TestC"]}]`),
		"--exit-code-file", write("code", "1\n"), "--output", output,
	}, io.Discard)
	if err != nil || status != statusPassed {
		t.Fatalf("status %d, err %v", status, err)
	}
	for rank, want := range []string{"", "TestB failed\nB is broken", ""} {
		got, err := os.ReadFile(filepath.Join(output, "0", fmt.Sprint(rank)))
		if err != nil || string(got) != want {
			t.Errorf("result %d: %q, %v, want %q", rank, got, err, want)
		}
	}

	// One package: its results are in the directory 0, as they are with the
	// report; and the files of an unreadable report have the end of the stderr,
	// which is cut to the diagnostic bound.
	long := strings.Repeat("e", 2*diagnosticLimit)
	status, err = run([]string{
		"--from-failed", write("none.json", ""), "--stderr", write("stderr", long),
		"--selection", write("selection.json", `[{"pkg":"example.com/p","names":["TestB","TestA","TestC"]}]`),
		"--exit-code-file", write("code", "137"), "--output", output,
	}, io.Discard)
	if err != nil || status != statusPassed {
		t.Fatalf("status %d, err %v", status, err)
	}
	got, err := os.ReadFile(filepath.Join(output, "0", "2"))
	if err != nil || !strings.HasPrefix(string(got), "the test exec exited 137, and go-test-report's report of the failed tests could not be read\n") || len(got) > 2*diagnosticLimit {
		t.Fatalf("result 2: %d bytes, %v, %.150q", len(got), err, got)
	}

	for name, selection := range map[string]string{
		"two packages": `[{"pkg":"example.com/p","names":["TestA"]},{"pkg":"example.com/q","names":["TestA"]}]`,
		"no package":   `[]`,
	} {
		status, err = run([]string{
			"--from-failed", write("printed.json", string(printed)), "--stderr", write("stderr", ""),
			"--selection", write("selection.json", selection),
			"--exit-code-file", write("code", "1"), "--output", output,
		}, io.Discard)
		if err == nil || status != statusError {
			t.Errorf("%s: status %d, err %v, want an error", name, status, err)
		}
	}
}
