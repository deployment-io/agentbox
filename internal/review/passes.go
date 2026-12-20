package review

import (
	"bufio"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// The pass names this release knows. A pass is a focused examination of the
// diff against one review parameter; the runner names the ones it wants in
// REVIEW_PASSES and the cost gate below narrows the list further.
const (
	PassSecurity    = "security"
	PassCorrectness = "correctness"
	PassSpec        = "spec"
	PassDeploy      = "deploy"

	PassTesting         = "testing"
	PassPerformance     = "performance"
	PassMaintainability = "maintainability"
	PassReliability     = "reliability"
)

// Every review parameter, in the numbering kit's review_enums uses. agentbox
// deliberately does not import kit — it is a standalone module — so these
// names are a hand-mirror, in the same spirit as the caps in extract.go.
//
// ALL EIGHT appear in every coverage list. A parameter whose pass did not run
// and was not skipped reports NotChecked, which is the whole point of having a
// coverage list at all: "no findings" and "nothing looked" must not be the
// same answer.
var allParameters = []string{
	"security",
	"correctness",
	"spec conformance",
	"testing",
	"deploy readiness",
	"performance",
	"maintainability",
	"reliability",
}

// parameterForPass maps a pass to the parameter it reports against.
var parameterForPass = map[string]string{
	PassSecurity:    "security",
	PassCorrectness: "correctness",
	PassSpec:        "spec conformance",
	PassDeploy:      "deploy readiness",

	PassTesting:         "testing",
	PassPerformance:     "performance",
	PassMaintainability: "maintainability",
	PassReliability:     "reliability",
}

// Coverage state names, as they cross the wire to the runner and on to kit's
// review_enums.ParseCoverageState.
const (
	stateChecked    = "checked"
	stateNotChecked = "not checked"
	stateSkipped    = "skipped"
)

// The reasons the cost gate gives. Pinned as constants because the runner
// renders them into a PR body and a human reads them there: "documentation-only
// change" is an explanation, "skipped" on its own is a shrug.
const (
	ReasonNoChanges    = "no changes in the diff"
	ReasonDocsOnly     = "documentation-only change"
	ReasonLockfileOnly = "lockfile-only change"
	ReasonNoSpec       = "no spec for this change"
	ReasonTestsOnly    = "test-only change"
	ReasonStylesOnly   = "style-only change"
	ReasonNoPass       = "no pass for this parameter in this release"
	ReasonNotRequested = "not requested for this review"

	ReasonNoDeployContext = "no deployed service found for the changed repositories"
)

// SelectPasses decides which of the requested passes actually run, and why the
// others did not. spec is REVIEW_SPEC as the runner supplied it.
//
// This is a COST GATE, not a correctness one. A review run costs a model call
// per Step, and spending it on a change that cannot contain what the pass
// looks for is spending it on nothing:
//
//	no changes at all  — every pass skips; there is nothing to look at.
//	documentation only — security and correctness skip. A prose change cannot
//	                     introduce an injection or an off-by-one.
//	lockfiles only     — security RUNS (a dependency bump is exactly the shape
//	                     of a supply-chain problem) and correctness skips,
//	                     because a lockfile has no logic to get wrong.
//
// The spec pass asks a different question — did the change do what the Task
// asked — so neither the documentation nor the lockfile rule applies to it: a
// Task can be asked to change documentation or bump a dependency, and whether
// it did is exactly what that pass looks at. It skips on an empty diff like
// the others, and when there is no spec to judge against.
//
// The deploy pass follows the documentation and lockfile rules — neither kind
// of change alters how a service builds or starts — and then needs something
// to judge against: a row in <workDir>/context/services.json for one of the
// changed repositories. Without one there is no deployed service to check the
// change against, and the pass stands down with ReasonNoDeployContext.
//
// The testing, performance, maintainability and reliability passes follow the
// documentation and lockfile rules too. On top of them:
//
//	tests only         — performance and reliability skip. Test code does not
//	                     run on a request path or meet an outside failure.
//	styles and images  — testing, performance and reliability skip. A
//	                     stylesheet has no behaviour to test, no cost that
//	                     grows with data and no outside call to fail.
//
// Maintainability has no rule of its own: a test or a stylesheet can break a
// written rule or duplicate an existing one as easily as code can.
//
// Anything else runs every requested pass. The gate is deliberately narrow:
// it fires only on changes where the skip is obvious, because a pass that
// skips when it should have run reports a clean review of code nobody read.
func SelectPasses(requested []string, diff Diff, spec, workDir string) (passes []string, skipped map[string]string) {
	skipped = map[string]string{}
	noSpec := strings.TrimSpace(spec) == ""
	for _, p := range requested {
		if reason := skipReason(p, diff, noSpec, workDir); reason != "" {
			skipped[p] = reason
			continue
		}
		passes = append(passes, p)
	}
	return passes, skipped
}

// skipReason is the gate for one pass: the reason it stands down, or "" when
// it runs.
func skipReason(pass string, diff Diff, noSpec bool, workDir string) string {
	switch {
	case diff.Empty():
		return ReasonNoChanges
	case pass == PassSpec:
		if noSpec {
			return ReasonNoSpec
		}
		return ""
	case allPathsAre(diff.Paths, isDocumentationPath):
		return ReasonDocsOnly
	case allPathsAre(diff.Paths, isLockfilePath) && pass != PassSecurity:
		return ReasonLockfileOnly
	case pass == PassDeploy && !hasDeployContext(workDir, diff):
		return ReasonNoDeployContext
	case (pass == PassPerformance || pass == PassReliability) && allPathsAre(diff.Paths, isTestPath):
		return ReasonTestsOnly
	case (pass == PassTesting || pass == PassPerformance || pass == PassReliability) && allPathsAre(diff.Paths, isStyleOrImagePath):
		return ReasonStylesOnly
	}
	return ""
}

// ServicesFile is where the runner puts the organization's service map,
// relative to the work dir: one JSON object per line.
const ServicesFile = "context/services.json"

// repoDirPrefix is the "<digits>-" the runner puts in front of each
// repository directory to keep two checkouts of the same name apart.
var repoDirPrefix = regexp.MustCompile(`^[0-9]+-`)

// repoName is a repository directory's name as services.json spells it:
// "0-deployment-io/kit" is "deployment-io/kit".
func repoName(dir string) string {
	return repoDirPrefix.ReplaceAllString(filepath.ToSlash(dir), "")
}

// hasDeployContext reports whether services.json has a row for a repository
// this change touches. A missing or unreadable file means no, and a malformed
// line is skipped: the file is context, and one bad row must not decide the
// gate for the rest.
func hasDeployContext(workDir string, diff Diff) bool {
	changed := map[string]bool{}
	for _, r := range diff.Repos {
		changed[strings.ToLower(repoName(r.Dir))] = true
	}
	if len(changed) == 0 {
		return false
	}
	f, err := os.Open(filepath.Join(workDir, ServicesFile))
	if err != nil {
		return false
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		var row struct {
			Repo string `json:"repo"`
		}
		if json.Unmarshal(scanner.Bytes(), &row) != nil {
			continue
		}
		if repo := strings.ToLower(strings.TrimSpace(row.Repo)); repo != "" && changed[repo] {
			return true
		}
	}
	return false
}

// BuildCoverage produces the coverage list: EXACTLY ONE ENTRY PER PARAMETER,
// in a fixed order, so a reader can tell at a glance what was and was not
// examined.
//
// A parameter is Checked when a pass ran for it, Skipped when the cost gate
// stood one down (carrying the gate's reason), and NotChecked otherwise: with
// ReasonNotRequested when this release has a pass for it that the runner did
// not ask for, and ReasonNoPass when it ships no pass for it at all.
func BuildCoverage(passes []string, skipped map[string]string) []Coverage {
	ran := map[string]bool{}
	for _, p := range passes {
		if parameter, ok := parameterForPass[p]; ok {
			ran[parameter] = true
		}
	}
	skippedByParameter := map[string]string{}
	for p, reason := range skipped {
		if parameter, ok := parameterForPass[p]; ok {
			skippedByParameter[parameter] = reason
		}
	}

	hasPass := map[string]bool{}
	for _, parameter := range parameterForPass {
		hasPass[parameter] = true
	}

	coverage := make([]Coverage, 0, len(allParameters))
	for _, parameter := range allParameters {
		switch {
		case ran[parameter]:
			coverage = append(coverage, Coverage{Parameter: parameter, State: stateChecked})
		case skippedByParameter[parameter] != "":
			coverage = append(coverage, Coverage{Parameter: parameter, State: stateSkipped, Reason: skippedByParameter[parameter]})
		case hasPass[parameter]:
			coverage = append(coverage, Coverage{Parameter: parameter, State: stateNotChecked, Reason: ReasonNotRequested})
		default:
			coverage = append(coverage, Coverage{Parameter: parameter, State: stateNotChecked, Reason: ReasonNoPass})
		}
	}
	return coverage
}

func allPathsAre(paths []string, is func(string) bool) bool {
	if len(paths) == 0 {
		return false
	}
	for _, p := range paths {
		if !is(p) {
			return false
		}
	}
	return true
}

// documentationExtensions and imageExtensions are the file kinds a security or
// correctness pass has nothing to say about.
var documentationExtensions = map[string]bool{
	".md": true, ".mdx": true, ".rst": true, ".txt": true,
}

var imageExtensions = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true,
	".svg": true, ".webp": true, ".ico": true, ".bmp": true,
}

// isDocumentationPath reports whether a path is prose or an image — the
// documentation-only gate's unit.
//
// It decides by file name and extension only: a path's folder never makes it
// documentation, so code inside a docs/ directory (a docs site's components,
// a Sphinx conf.py) is code and gets reviewed. LICENSE counts by name: it has
// no extension and is the one such file that shows up in real diffs.
func isDocumentationPath(p string) bool {
	p = strings.TrimPrefix(path.Clean(strings.ReplaceAll(p, "\\", "/")), "./")
	base := path.Base(p)
	if base == "LICENSE" || base == "LICENSE.md" || base == "LICENCE" || base == "NOTICE" {
		return true
	}
	ext := strings.ToLower(path.Ext(base))
	return documentationExtensions[ext] || imageExtensions[ext]
}

// lockfileNames are the dependency lockfiles a security pass still wants to
// see — a bumped transitive dependency is a supply-chain change — and a
// correctness pass has nothing to say about.
var lockfileNames = map[string]bool{
	"package-lock.json": true,
	"yarn.lock":         true,
	"pnpm-lock.yaml":    true,
	"go.sum":            true,
	"Cargo.lock":        true,
	"poetry.lock":       true,
	"Gemfile.lock":      true,
	"composer.lock":     true,
}

func isLockfilePath(p string) bool {
	return lockfileNames[path.Base(strings.ReplaceAll(p, "\\", "/"))]
}

// testFileExtensions are the JavaScript and TypeScript extensions a
// *.test.<ext> or *.spec.<ext> file can carry.
var testFileExtensions = map[string]bool{
	"ts": true, "tsx": true, "js": true, "jsx": true, "mjs": true, "cjs": true,
}

// testDirectories make every file under them test material, whatever its name.
var testDirectories = map[string]bool{
	"testdata": true, "__tests__": true, "__snapshots__": true,
}

// isTestPath reports whether a path is a test file — the test-only gate's
// unit. It decides by the conventions the toolchains themselves use: Go's
// _test.go, Jest's and Vitest's .test/.spec, pytest's test_*.py and *_test.py,
// and the fixture and snapshot directories next to them.
func isTestPath(p string) bool {
	p = strings.TrimPrefix(path.Clean(strings.ReplaceAll(p, "\\", "/")), "./")
	segments := strings.Split(p, "/")
	for _, dir := range segments[:len(segments)-1] {
		if testDirectories[dir] {
			return true
		}
	}
	base := segments[len(segments)-1]
	if strings.HasSuffix(base, "_test.go") {
		return true
	}
	if strings.HasSuffix(base, ".py") {
		stem := strings.TrimSuffix(base, ".py")
		return strings.HasPrefix(stem, "test_") || strings.HasSuffix(stem, "_test")
	}
	parts := strings.Split(base, ".")
	if n := len(parts); n >= 3 && testFileExtensions[parts[n-1]] {
		return parts[n-2] == "test" || parts[n-2] == "spec"
	}
	return false
}

var styleExtensions = map[string]bool{
	".css": true, ".scss": true, ".sass": true, ".less": true,
}

// isStyleOrImagePath reports whether a path is a stylesheet or an image — the
// style-only gate's unit.
func isStyleOrImagePath(p string) bool {
	ext := strings.ToLower(path.Ext(strings.ReplaceAll(p, "\\", "/")))
	return styleExtensions[ext] || imageExtensions[ext]
}
