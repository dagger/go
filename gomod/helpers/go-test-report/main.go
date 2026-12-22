// go-test-report streams a go test -json report once and writes a bounded
// failure message (or an empty passing result) for each selected test check.
// It also passes the selected tests of a package whose test binary exited 0
// without printing PASS and without running a test.
// With -print-failed it also prints the failed results, in a bounded report,
// and its exit status says whether there were any. With -from-failed it writes
// the result files from such a report, for a run whose files were lost with its
// failed exec.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const diagnosticLimit = 32 << 10

type selection struct {
	Pkg   string   `json:"pkg"`
	Names []string `json:"names"`
}

type event struct {
	Action, Package, ImportPath, Test, Output string
}

type check struct{ pkg, name string }

// tail keeps diagnostic memory bounded even when a passing test logs gigabytes.
type tail struct {
	data      []byte
	truncated bool
}

func (t *tail) Write(p []byte) (int, error) {
	n := len(p)
	if n >= diagnosticLimit {
		t.truncated = t.truncated || len(t.data) > 0 || n > diagnosticLimit
		t.data = append(t.data[:0], p[n-diagnosticLimit:]...)
	} else {
		if extra := len(t.data) + n - diagnosticLimit; extra > 0 {
			t.data = append(t.data[:0], t.data[extra:]...)
			t.truncated = true
		}
		t.data = append(t.data, p...)
	}
	return n, nil
}

func (t *tail) add(s string) { _, _ = t.Write([]byte(s)) }

func (t *tail) String() string {
	if t.truncated {
		return "[earlier output omitted; showing diagnostic tail]\n" + string(t.data)
	}
	return string(t.data)
}

type testResult struct {
	observed, failed, finished bool
	log                        tail
}

type packageResult struct {
	started, passed, failed, namedFailure, uncheckedTestFailure bool
	tests                                                       map[string]*testResult
	log                                                         tail

	// ran is whether any test has an event, exited whether the package passed
	// by its test binary's exit, not by having no test files, and sawPass
	// whether the binary printed PASS outside any test.
	ran, exited, sawPass bool
}

func summarize(report io.Reader, selections []selection, exitCode int, stderr io.Reader) (map[check]string, error) {
	packages := make(map[string]*packageResult)
	for _, s := range selections {
		if s.Pkg == "" {
			return nil, fmt.Errorf("invalid selected package %q", s.Pkg)
		}
		if _, exists := packages[s.Pkg]; exists {
			return nil, fmt.Errorf("duplicate selected package %q", s.Pkg)
		}
		p := &packageResult{tests: make(map[string]*testResult)}
		for _, name := range s.Names {
			if name == "" || strings.Contains(name, "/") {
				return nil, fmt.Errorf("invalid selected test %q", name)
			}
			if _, exists := p.tests[name]; exists {
				return nil, fmt.Errorf("duplicate selected test %q in %s", name, s.Pkg)
			}
			p.tests[name] = &testResult{}
		}
		packages[s.Pkg] = p
	}
	anyFailure := false
	decoder := json.NewDecoder(report)
	for {
		var e event
		if err := decoder.Decode(&e); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("decode test report: %w", err)
		}
		pkg := e.Package
		if pkg == "" {
			pkg = e.ImportPath
		}
		p := packages[pkg]
		if p == nil {
			p = &packageResult{}
			packages[pkg] = p
		}
		p.started = true
		p.log.add(e.Output)
		if e.Test == "" && e.Action == "output" && strings.TrimRight(e.Output, "\r\n") == "PASS" {
			p.sawPass = true
		}
		if e.Action == "fail" {
			anyFailure = true
		}
		if e.Test == "" {
			p.failed = p.failed || e.Action == "fail"
			p.passed = p.passed || e.Action == "pass" || e.Action == "skip"
			p.exited = p.exited || e.Action == "pass"
			continue
		}
		p.ran = true
		top, _, _ := strings.Cut(e.Test, "/")
		t := p.tests[top]
		if e.Action == "fail" {
			p.namedFailure = true
			p.uncheckedTestFailure = p.uncheckedTestFailure || t == nil
		}
		if t != nil {
			t.observed = true
			t.log.add(e.Output)
			if e.Test == top {
				t.failed = t.failed || e.Action == "fail"
				t.finished = t.finished || e.Action == "pass" || e.Action == "skip"
			}
		}
	}
	var stderrTail tail
	if _, err := io.Copy(&stderrTail, stderr); err != nil {
		return nil, fmt.Errorf("read test stderr: %w", err)
	}
	globalFailure := ""
	if exitCode != 0 && !anyFailure {
		globalFailure = fmt.Sprintf("shared test command failed (go test exit %d)\n%s", exitCode, stderrTail.String())
	}
	results := make(map[check]string)
	for _, s := range selections {
		p := packages[s.Pkg]
		// testing.M.Run prints PASS on every exit 0, even when it ran no test,
		// except under -list and in a fuzz worker (testing.go, (*M).Run). A
		// test binary that exits 0 without printing PASS and without running a
		// test therefore never called m.Run, as a TestMain does that skips its
		// package. go test passes that package, so its selected tests pass. A
		// test that did not run still fails when some other test ran, or when
		// m.Run was called and found none, with or without -bench or -fuzz.
		//
		// Under -list, which a project's GOFLAGS can set, no package prints
		// PASS, so every package passes, as it does for go test.
		skipped := exitCode == 0 && p.exited && !p.ran && !p.sawPass
		for _, name := range s.Names {
			t := p.tests[name]
			failure := globalFailure
			if failure == "" {
				switch {
				case t.failed:
					failure = name + " failed\n" + t.log.String()
				case p.uncheckedTestFailure || (p.failed && !p.namedFailure):
					failure = fmt.Sprintf("package failed outside a selected test check (go test exit %d)\n%s%s", exitCode, p.log.String(), stderrTail.String())
				case t.finished:
				case skipped:
				case !t.observed && p.passed:
					// go test left the test out: a build constraint excluded the file
					// declaring it, or m.Run did not select it.
					failure = fmt.Sprintf("%s did not run: go test passed %s without it\n%s", name, s.Pkg, p.log.String())
				case !t.observed && p.failed && p.namedFailure:
					// -failfast stopped the package at a represented failure before
					// this test started, or the test binary left it out.
					failure = fmt.Sprintf("%s did not run: go test failed %s without running it\n%s", name, s.Pkg, p.log.String())
				case !p.started && anyFailure:
					// With -failfast, go test starts no further package once one
					// fails, and a package it never starts has no events at all.
					failure = fmt.Sprintf("%s did not run: go test stopped before starting %s, after a failure\n", name, s.Pkg)
				default:
					failure = fmt.Sprintf("no successful result for %s (go test exit %d)\n%s%s", name, exitCode, p.log.String(), stderrTail.String())
				}
			}
			// Headers and combined package/stderr logs are bounded too, so every
			// result stays comfortably below File.contents' limit.
			if len(failure) > 3*diagnosticLimit {
				failure = failure[:3*diagnosticLimit] + "\n[remaining diagnostics omitted]\n"
			}
			results[check{s.Pkg, name}] = failure
		}
	}
	return results, nil
}

// printLimit bounds the report -print-failed prints. The engine keeps only the
// last 100 KiB of a failed exec's stdout, and a report cut at its start does
// not decode.
const printLimit = 90 << 10

// omitted ends a failure text that was cut short.
const omitted = "\n[remaining diagnostics omitted]\n"

// Exit statuses of -print-failed: the results are all passes, some failed, or
// the report could not be made.
const (
	statusPassed = 0
	statusFailed = 1
	statusError  = 2
)

// failedResult is one failed test: its rank among the selected tests, which is
// the index of its name in their byte order, and its failure. The text is
// empty when it was dropped to fit the report.
type failedResult struct {
	Rank int    `json:"rank"`
	Text string `json:"text"`
}

// failedReport is what -print-failed prints, one JSON object. It lists every
// failed test of the selection, or has Overflow and lists none, so that a
// reader never takes a failed test for a passed one: Tests selected tests,
// Count of them failed, Failed in rank order.
type failedReport struct {
	Tests    int            `json:"tests"`
	Count    int            `json:"count"`
	Overflow bool           `json:"overflow"`
	Failed   []failedResult `json:"failed"`
}

func marshalReport(r failedReport) []byte {
	if r.Failed == nil {
		r.Failed = []failedResult{}
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	// Failure texts are full of <, > and &, which would grow six-fold.
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(r); err != nil {
		panic(err) // The types hold nothing that fails to encode.
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n"))
}

// encodeFailed is the report of the failed tests among tests selected, at most
// limit bytes. Every failed rank is in it, and what gives is the text: the
// texts are cut to the longest length at which the report fits, and dropped
// when even that is none. When the ranks alone do not fit it has Overflow and
// no failed test.
//
// The texts of thousands of failed tests can add up to hundreds of megabytes,
// which no candidate report may hold: each candidate counts its raw text, which
// its encoding is never shorter than, and is dropped before it is built or
// encoded when that is over what the limit leaves after the ranks.
func encodeFailed(tests int, failed []failedResult, limit int) []byte {
	ranks := make([]failedResult, len(failed))
	for i, f := range failed {
		ranks[i].Rank = f.Rank
	}
	bare := marshalReport(failedReport{Tests: tests, Count: len(failed), Failed: ranks})
	if len(bare) > limit {
		return marshalReport(failedReport{Tests: tests, Count: len(failed), Overflow: true})
	}
	room := limit - len(bare)
	// with is the report of the texts cut to cut bytes, or whole for a negative
	// cut, and whether it fits.
	with := func(cut int) ([]byte, bool) {
		shown := make([]failedResult, len(failed))
		raw := 0
		for i, f := range failed {
			if cut >= 0 && len(f.Text) > cut {
				f.Text = cutText(f.Text, cut)
			}
			if raw += len(f.Text); raw > room {
				return nil, false
			}
			shown[i] = f
		}
		out := marshalReport(failedReport{Tests: tests, Count: len(failed), Failed: shown})
		return out, len(out) <= limit
	}
	if out, fits := with(-1); fits {
		return out
	}
	longest := 0
	for _, f := range failed {
		longest = max(longest, len(f.Text))
	}
	// A cut that fits is kept whatever the cuts between do: the report grows
	// with the cut but for the omission note, which a text that fits whole
	// does not carry.
	best := bare
	for lo, hi := 1, longest; lo <= hi; {
		mid := (lo + hi) / 2
		if out, fits := with(mid); fits {
			best, lo = out, mid+1
		} else {
			hi = mid - 1
		}
	}
	return best
}

// cutText is text cut to at most cut bytes, in whole characters, and ending in
// the note that it was cut; none of it when cut is 0.
func cutText(text string, cut int) string {
	if cut == 0 {
		return ""
	}
	end := cut
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + omitted
}

// printedFailure is one failed test of a report as read back: a rank that is
// missing is not rank 0.
type printedFailure struct {
	Rank *int   `json:"rank"`
	Text string `json:"text"`
}

// resultsFromFailed is the result of each of the tests selected in pkg, in rank
// order, from what a failed test exec left: the report -print-failed printed,
// the exec's exit code, and the end of its stderr. Each failed test gets its own
// text, as when the exec passes the results on. A report that does not decode,
// is for other tests, lists no failed test although the exec failed, counts
// differently than it lists, or has a rank that is missing, out of range or
// twice, cannot be relied on: it fails every test with the exit code and the
// stderr. So does a report that only counts the failed tests, as the one of an
// overflow does, with a message that says so.
func resultsFromFailed(pkg string, tests int, printed []byte, exitCode int, stderr string) []string {
	texts := make([]string, tests)
	all := func(text string) []string {
		for i := range texts {
			texts[i] = text
		}
		return texts
	}
	unreadable := fmt.Sprintf("the test exec exited %d, and go-test-report's report of the failed tests could not be read\n%s", exitCode, stderr)
	var report struct {
		Tests    int                `json:"tests"`
		Count    int                `json:"count"`
		Overflow bool               `json:"overflow"`
		Failed   *[]*printedFailure `json:"failed"`
	}
	if err := json.Unmarshal(printed, &report); err != nil || report.Failed == nil || report.Tests != tests {
		return all(unreadable)
	}
	// The exec failed, so a test did: the report of a run with none is not one
	// to take for a pass.
	if report.Count < 1 || report.Count > tests {
		return all(unreadable)
	}
	if report.Overflow {
		return all(fmt.Sprintf("too many failed tests to report: %d of the %d tests of %s failed (the test exec exited %d)", report.Count, report.Tests, pkg, exitCode))
	}
	failed := *report.Failed
	if len(failed) != report.Count {
		return all(unreadable)
	}
	listed := make(map[int]bool, len(failed))
	for _, f := range failed {
		if f == nil || f.Rank == nil || *f.Rank < 0 || *f.Rank >= tests || listed[*f.Rank] {
			return all(unreadable)
		}
		listed[*f.Rank] = true
	}
	for _, f := range failed {
		texts[*f.Rank] = f.Text
		if f.Text == "" {
			texts[*f.Rank] = "failed; the full output is in the test's log"
		}
	}
	return texts
}

// writeResult writes the result of the test of the rank, in the package of the
// index, under output.
func writeResult(output string, packageIndex, rank int, text string) error {
	file := filepath.Join(output, fmt.Sprint(packageIndex), fmt.Sprint(rank))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	return os.WriteFile(file, []byte(text), 0o644)
}

// fromFailed writes the result files of the one selected package from what its
// failed test exec left, which is the report -print-failed printed, in the file
// printedPath. The exec's stderr and exit code are in the files of -stderr and
// -exit-code-file.
func fromFailed(printedPath, stderrPath, exitCodePath, output string, selections []selection) error {
	if len(selections) != 1 {
		return fmt.Errorf("-from-failed rebuilds the results of one selected package, not %d", len(selections))
	}
	printed, err := os.ReadFile(printedPath)
	if err != nil {
		return err
	}
	stderr, err := os.Open(stderrPath)
	if err != nil {
		return err
	}
	defer stderr.Close()
	var stderrTail tail
	if _, err := io.Copy(&stderrTail, stderr); err != nil {
		return fmt.Errorf("read exec stderr: %w", err)
	}
	exitCode, err := readExitCode(exitCodePath)
	if err != nil {
		return err
	}
	s := selections[0]
	sort.Strings(s.Names)
	for rank, text := range resultsFromFailed(s.Pkg, len(s.Names), printed, exitCode, stderrTail.String()) {
		if err := writeResult(output, 0, rank, text); err != nil {
			return err
		}
	}
	return nil
}

func readExitCode(path string) (int, error) {
	code, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	exitCode, err := strconv.Atoi(strings.TrimSpace(string(code)))
	if err != nil {
		return 0, fmt.Errorf("read exit code: %w", err)
	}
	return exitCode, nil
}

// run writes the result files and, with -print-failed, prints the report of
// the failed ones to stdout. It returns the exit status the program should
// have: with -print-failed, whether any selected test failed. With -from-failed
// it writes the result files of a package whose test exec failed instead.
func run(args []string, stdout io.Writer) (int, error) {
	flags := flag.NewFlagSet("go-test-report", flag.ContinueOnError)
	reportPath := flags.String("report", "", "go test JSON report")
	selectionPath := flags.String("selection", "", "selected package/test names")
	stderrPath := flags.String("stderr", "", "go test stderr")
	exitCodePath := flags.String("exit-code-file", "", "file holding go test's exit code")
	output := flags.String("output", "", "result directory")
	printFailed := flags.Bool("print-failed", false, "print a report of the failed results, for one selected package, and exit 1 when any failed")
	fromFailedPath := flags.String("from-failed", "", "file holding what -print-failed printed in a failed run: write the results of the one selected package from it, with -stderr and -exit-code-file being those of that run's exec")
	if err := flags.Parse(args); err != nil {
		return statusError, err
	}
	data, err := os.ReadFile(*selectionPath)
	if err != nil {
		return statusError, err
	}
	var selections []selection
	if err := json.Unmarshal(data, &selections); err != nil {
		return statusError, err
	}
	if *fromFailedPath != "" {
		if err := fromFailed(*fromFailedPath, *stderrPath, *exitCodePath, *output, selections); err != nil {
			return statusError, err
		}
		return statusPassed, nil
	}
	if *printFailed && len(selections) != 1 {
		return statusError, fmt.Errorf("-print-failed reports one selected package, not %d", len(selections))
	}
	report, err := os.Open(*reportPath)
	if err != nil {
		return statusError, err
	}
	defer report.Close()
	stderr, err := os.Open(*stderrPath)
	if err != nil {
		return statusError, err
	}
	defer stderr.Close()
	exitCode, err := readExitCode(*exitCodePath)
	if err != nil {
		return statusError, err
	}
	results, err := summarize(report, selections, exitCode, stderr)
	if err != nil {
		return statusError, err
	}
	// Match the byte-order ranks used by GoTestResults.assertPassed. Identifiers
	// never enter filesystem paths, including long names and Unicode names.
	sort.Slice(selections, func(i, j int) bool { return selections[i].Pkg < selections[j].Pkg })
	var failures []failedResult
	for packageIndex, s := range selections {
		sort.Strings(s.Names)
		for testIndex, name := range s.Names {
			text := results[check{s.Pkg, name}]
			if err := writeResult(*output, packageIndex, testIndex, text); err != nil {
				return statusError, err
			}
			if text != "" {
				failures = append(failures, failedResult{testIndex, text})
			}
		}
	}
	if !*printFailed {
		return statusPassed, nil
	}
	if _, err := stdout.Write(encodeFailed(len(selections[0].Names), failures, printLimit)); err != nil {
		return statusError, err
	}
	if len(failures) > 0 {
		return statusFailed, nil
	}
	return statusPassed, nil
}

func main() {
	status, err := run(os.Args[1:], os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	os.Exit(status)
}
