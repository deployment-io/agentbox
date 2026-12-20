package review

import "testing"

var requested = []string{PassSecurity, PassCorrectness}

// The cost gate's whole job: decide when a model call would be spent on
// nothing. Each row below is a change shape and the answer it earns.
func TestSelectPassesCostGate(t *testing.T) {
	for _, tc := range []struct {
		name        string
		paths       []string
		wantPasses  []string
		wantSkipped map[string]string
	}{
		{
			name:        "an ordinary code change runs both passes",
			paths:       []string{"0-acme/api/handler.go", "0-acme/api/README.md"},
			wantPasses:  []string{PassSecurity, PassCorrectness},
			wantSkipped: map[string]string{},
		},
		{
			name:       "documentation only skips both",
			paths:      []string{"0-acme/api/README.md", "0-acme/api/docs/design.mdx", "0-acme/api/LICENSE", "0-acme/api/logo.png"},
			wantPasses: nil,
			wantSkipped: map[string]string{
				PassSecurity:    ReasonDocsOnly,
				PassCorrectness: ReasonDocsOnly,
			},
		},
		{
			name:        "documentation under docs/ skips both",
			paths:       []string{"0-acme/api/docs/guide.md", "0-acme/api/docs/design.mdx", "0-acme/api/docs/img/arch.png", "0-acme/api/README.md", "0-acme/api/LICENSE"},
			wantPasses:  nil,
			wantSkipped: map[string]string{PassSecurity: ReasonDocsOnly, PassCorrectness: ReasonDocsOnly},
		},
		{
			// A docs/ folder holds a docs site's code as often as its prose.
			name:        "code under docs/ runs both passes",
			paths:       []string{"1-acme/web/components/docs/DocsContent.tsx", "1-acme/web/app/docs/[topic]/page.tsx", "0-acme/api/docs/x.go", "0-acme/api/docs/conf.py"},
			wantPasses:  []string{PassSecurity, PassCorrectness},
			wantSkipped: map[string]string{},
		},
		{
			name:        "prose beside code under docs/ is an ordinary change",
			paths:       []string{"0-acme/api/docs/guide.md", "0-acme/api/docs/x.go"},
			wantPasses:  []string{PassSecurity, PassCorrectness},
			wantSkipped: map[string]string{},
		},
		{
			name:        "lockfiles only keep security and stand correctness down",
			paths:       []string{"0-acme/api/go.sum", "1-acme/web/package-lock.json", "1-acme/web/yarn.lock"},
			wantPasses:  []string{PassSecurity},
			wantSkipped: map[string]string{PassCorrectness: ReasonLockfileOnly},
		},
		{
			name:       "a lockfile beside real code is an ordinary change",
			paths:      []string{"0-acme/api/go.sum", "0-acme/api/main.go"},
			wantPasses: []string{PassSecurity, PassCorrectness},
			// A dependency bump plus the code that uses it is exactly the
			// change a correctness pass should read.
			wantSkipped: map[string]string{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diff := Diff{Paths: tc.paths}
			passes, skipped := SelectPasses(requested, diff, "", "")
			if !equalStrings(passes, tc.wantPasses) {
				t.Errorf("passes = %v, want %v", passes, tc.wantPasses)
			}
			if len(skipped) != len(tc.wantSkipped) {
				t.Errorf("skipped = %v, want %v", skipped, tc.wantSkipped)
			}
			for pass, reason := range tc.wantSkipped {
				if skipped[pass] != reason {
					t.Errorf("skipped[%q] = %q, want %q", pass, skipped[pass], reason)
				}
			}
		})
	}
}

// An empty diff is its own reason, distinct from documentation-only: the PR
// body says which, and the two mean different things to a reader.
func TestSelectPassesSkipsEverythingForAnEmptyDiff(t *testing.T) {
	passes, skipped := SelectPasses(requested, Diff{}, "", "")
	if len(passes) != 0 {
		t.Errorf("passes = %v, want none", passes)
	}
	for _, pass := range requested {
		if skipped[pass] != ReasonNoChanges {
			t.Errorf("skipped[%q] = %q, want %q", pass, skipped[pass], ReasonNoChanges)
		}
	}
}

// Every parameter appears exactly once, always. A parameter that simply went
// missing from the list would read as "not applicable" rather than "nobody
// looked".
func TestBuildCoverageCoversEveryParameterExactlyOnce(t *testing.T) {
	coverage := BuildCoverage([]string{PassSecurity}, map[string]string{PassCorrectness: ReasonLockfileOnly})
	if len(coverage) != len(allParameters) {
		t.Fatalf("coverage has %d entries, want %d", len(coverage), len(allParameters))
	}
	seen := map[string]int{}
	for _, c := range coverage {
		seen[c.Parameter]++
	}
	for _, parameter := range allParameters {
		if seen[parameter] != 1 {
			t.Errorf("parameter %q appears %d times, want exactly 1", parameter, seen[parameter])
		}
	}

	byParameter := map[string]Coverage{}
	for _, c := range coverage {
		byParameter[c.Parameter] = c
	}
	if got := byParameter["security"]; got.State != stateChecked {
		t.Errorf("security = %+v, want checked", got)
	}
	if got := byParameter["correctness"]; got.State != stateSkipped || got.Reason != ReasonLockfileOnly {
		t.Errorf("correctness = %+v, want skipped with the lockfile reason", got)
	}
	// The six this release has a pass for but nobody asked for.
	for _, parameter := range []string{"spec conformance", "testing", "deploy readiness", "performance", "maintainability", "reliability"} {
		if got := byParameter[parameter]; got.State != stateNotChecked || got.Reason != ReasonNotRequested {
			t.Errorf("%s = %+v, want not checked, not requested", parameter, got)
		}
	}
}

// Every pass in this release reports under a parameter, so no parameter is
// left with "no pass" any more.
func TestEveryParameterHasAPass(t *testing.T) {
	for _, c := range BuildCoverage(nil, nil) {
		if c.State != stateNotChecked || c.Reason != ReasonNotRequested {
			t.Errorf("%s = %+v, want not checked, not requested", c.Parameter, c)
		}
	}
}

var allPasses = []string{PassSecurity, PassCorrectness, PassTesting, PassPerformance, PassMaintainability, PassReliability}

// The four focused passes follow the documentation and lockfile rules, and
// add their own for test-only and style-only changes.
func TestSelectPassesGatesTheFocusedPasses(t *testing.T) {
	for _, tc := range []struct {
		name        string
		paths       []string
		wantPasses  []string
		wantSkipped map[string]string
	}{
		{
			name:        "code runs every pass",
			paths:       []string{"0-acme/app-server/handler.go"},
			wantPasses:  allPasses,
			wantSkipped: map[string]string{},
		},
		{
			name:       "documentation only skips every pass",
			paths:      []string{"README.md"},
			wantPasses: nil,
			wantSkipped: map[string]string{
				PassSecurity: ReasonDocsOnly, PassCorrectness: ReasonDocsOnly,
				PassTesting: ReasonDocsOnly, PassPerformance: ReasonDocsOnly,
				PassMaintainability: ReasonDocsOnly, PassReliability: ReasonDocsOnly,
			},
		},
		{
			name:       "lockfiles only keep security alone",
			paths:      []string{"0-acme/api/go.sum"},
			wantPasses: []string{PassSecurity},
			wantSkipped: map[string]string{
				PassCorrectness: ReasonLockfileOnly,
				PassTesting:     ReasonLockfileOnly, PassPerformance: ReasonLockfileOnly,
				PassMaintainability: ReasonLockfileOnly, PassReliability: ReasonLockfileOnly,
			},
		},
		{
			name: "tests only stand performance and reliability down",
			paths: []string{
				"0-acme/api/handler_test.go", "1-acme/web/src/App.test.tsx", "1-acme/web/src/x.spec.mjs",
				"2-acme/py/test_api.py", "2-acme/py/api_test.py", "0-acme/api/testdata/in.json",
				"1-acme/web/src/__tests__/helpers.ts", "1-acme/web/src/__snapshots__/App.snap",
			},
			wantPasses:  []string{PassSecurity, PassCorrectness, PassTesting, PassMaintainability},
			wantSkipped: map[string]string{PassPerformance: ReasonTestsOnly, PassReliability: ReasonTestsOnly},
		},
		{
			name:        "a test beside code is an ordinary change",
			paths:       []string{"0-acme/api/handler_test.go", "0-acme/api/handler.go"},
			wantPasses:  allPasses,
			wantSkipped: map[string]string{},
		},
		{
			name:       "styles only stand testing, performance and reliability down",
			paths:      []string{"1-acme/web/src/app.scss", "1-acme/web/src/BASE.CSS", "1-acme/web/a.sass", "1-acme/web/b.less", "1-acme/web/logo.png"},
			wantPasses: []string{PassSecurity, PassCorrectness, PassMaintainability},
			wantSkipped: map[string]string{
				PassTesting: ReasonStylesOnly, PassPerformance: ReasonStylesOnly, PassReliability: ReasonStylesOnly,
			},
		},
		{
			name:        "a style beside code is an ordinary change",
			paths:       []string{"1-acme/web/src/app.scss", "1-acme/web/src/App.tsx"},
			wantPasses:  allPasses,
			wantSkipped: map[string]string{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			passes, skipped := SelectPasses(allPasses, Diff{Paths: tc.paths}, "", "")
			if !equalStrings(passes, tc.wantPasses) {
				t.Errorf("passes = %v, want %v", passes, tc.wantPasses)
			}
			if len(skipped) != len(tc.wantSkipped) {
				t.Errorf("skipped = %v, want %v", skipped, tc.wantSkipped)
			}
			for pass, reason := range tc.wantSkipped {
				if skipped[pass] != reason {
					t.Errorf("skipped[%q] = %q, want %q", pass, skipped[pass], reason)
				}
			}
		})
	}
}

// The test-only and style-only rules never reach the deploy or spec passes.
func TestTestAndStyleRulesLeaveSpecAndDeployAlone(t *testing.T) {
	for _, paths := range [][]string{{"0-acme/api/handler_test.go"}, {"1-acme/web/app.scss"}} {
		_, skipped := SelectPasses([]string{PassSpec, PassDeploy}, Diff{Paths: paths}, someSpec, t.TempDir())
		if _, ok := skipped[PassSpec]; ok {
			t.Errorf("%v: spec skipped with %q", paths, skipped[PassSpec])
		}
		if skipped[PassDeploy] != ReasonNoDeployContext {
			t.Errorf("%v: deploy skipped with %q, want %q", paths, skipped[PassDeploy], ReasonNoDeployContext)
		}
	}
}

func TestIsTestPath(t *testing.T) {
	for p, want := range map[string]bool{
		"a/b_test.go": true, "a/b.go": false, "a/test.go": false,
		"a/App.test.tsx": true, "a/App.spec.js": true, "a/App.test.cjs": true, "a/App.test.py": false,
		"a/test_x.py": true, "a/x_test.py": true, "a/testing.py": false, "a/contest.py": false,
		"a/testdata/x.go": true, "a/__tests__/x.ts": true, "a/__snapshots__/x.snap": true,
		"a/tests/x.go": false, "testdata": false,
	} {
		if got := isTestPath(p); got != want {
			t.Errorf("isTestPath(%q) = %v, want %v", p, got, want)
		}
	}
}

// The folder never decides: only a file's name or extension makes it
// documentation.
func TestIsDocumentationPathIgnoresTheFolder(t *testing.T) {
	for p, want := range map[string]bool{
		"components/docs/DocsContent.tsx": false,
		"app/docs/[topic]/page.tsx":       false,
		"docs/x.go":                       false,
		"docs/conf.py":                    false,
		"docs":                            false,
		"docs/guide.md":                   true,
		"docs/design.mdx":                 true,
		"docs/img/arch.png":               true,
		"README.md":                       true,
		"LICENSE":                         true,
	} {
		if got := isDocumentationPath(p); got != want {
			t.Errorf("isDocumentationPath(%q) = %v, want %v", p, got, want)
		}
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

const someSpec = `{"Title":"Document the export","Acceptance":["README describes /export"]}`

// The spec pass asks whether the change did what the Task asked, and a Task can
// ask for a documentation change or a dependency bump, so neither the docs nor
// the lockfile rule stands it down. The other two keep today's gate.
func TestSelectPassesGatesTheSpecPassOnItsOwnTerms(t *testing.T) {
	all := []string{PassSecurity, PassCorrectness, PassSpec}
	for _, tc := range []struct {
		name        string
		paths       []string
		spec        string
		wantPasses  []string
		wantSkipped map[string]string
	}{
		{
			name:       "documentation only runs the spec pass alone",
			paths:      []string{"0-acme/api/README.md", "0-acme/api/docs/design.mdx"},
			spec:       someSpec,
			wantPasses: []string{PassSpec},
			wantSkipped: map[string]string{
				PassSecurity:    ReasonDocsOnly,
				PassCorrectness: ReasonDocsOnly,
			},
		},
		{
			name:        "lockfiles only run security and the spec pass",
			paths:       []string{"0-acme/api/go.sum"},
			spec:        someSpec,
			wantPasses:  []string{PassSecurity, PassSpec},
			wantSkipped: map[string]string{PassCorrectness: ReasonLockfileOnly},
		},
		{
			name:        "an ordinary change runs all three in the requested order",
			paths:       []string{"0-acme/api/handler.go"},
			spec:        someSpec,
			wantPasses:  all,
			wantSkipped: map[string]string{},
		},
		{
			name:        "a blank spec stands the spec pass down",
			paths:       []string{"0-acme/api/handler.go"},
			spec:        " \n\t ",
			wantPasses:  []string{PassSecurity, PassCorrectness},
			wantSkipped: map[string]string{PassSpec: ReasonNoSpec},
		},
		{
			name:       "an empty diff skips every pass with the no-changes reason",
			paths:      nil,
			spec:       someSpec,
			wantPasses: nil,
			wantSkipped: map[string]string{
				PassSecurity:    ReasonNoChanges,
				PassCorrectness: ReasonNoChanges,
				PassSpec:        ReasonNoChanges,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			passes, skipped := SelectPasses(all, Diff{Paths: tc.paths}, tc.spec, "")
			if !equalStrings(passes, tc.wantPasses) {
				t.Errorf("passes = %v, want %v", passes, tc.wantPasses)
			}
			if len(skipped) != len(tc.wantSkipped) {
				t.Errorf("skipped = %v, want %v", skipped, tc.wantSkipped)
			}
			for pass, reason := range tc.wantSkipped {
				if skipped[pass] != reason {
					t.Errorf("skipped[%q] = %q, want %q", pass, skipped[pass], reason)
				}
			}
		})
	}
}

func TestBuildCoverageReportsSpecConformance(t *testing.T) {
	byParameter := func(coverage []Coverage) map[string]Coverage {
		out := map[string]Coverage{}
		for _, c := range coverage {
			out[c.Parameter] = c
		}
		return out
	}

	ran := byParameter(BuildCoverage([]string{PassSpec}, map[string]string{PassSecurity: ReasonDocsOnly, PassCorrectness: ReasonDocsOnly}))
	if got := ran["spec conformance"]; got.State != stateChecked || got.Reason != "" {
		t.Errorf("spec conformance = %+v, want checked", got)
	}

	skipped := byParameter(BuildCoverage([]string{PassSecurity}, map[string]string{PassSpec: ReasonNoSpec}))
	if got := skipped["spec conformance"]; got.State != stateSkipped || got.Reason != ReasonNoSpec {
		t.Errorf("spec conformance = %+v, want skipped with the no-spec reason", got)
	}
}
