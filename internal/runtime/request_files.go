package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Sanidhya14321/goh/internal/core"
)

// What a request says about files, in its own words: which ones it names, and
// which must stay as they are. Read by pattern, so it can be wrong; every use
// of it is therefore bounded and leaves the model a way past it.

var (
	urlRe = regexp.MustCompile(`\w+://\S+`)
	// fileNameRe matches a path ending in a common text, data or code extension.
	fileNameRe = regexp.MustCompile(`(?:[\w.@~-]*/)*[\w@.-]*[\w@-]\.(?:md|txt|rst|tex|json|jsonl|ndjson|ya?ml|toml|ini|cfg|conf|env|csv|tsv|xml|html?|css|svg|[mc]?js|jsx|tsx?|py|ipynb|go|rs|java|kt|rb|php|c|h|cc|cpp|hpp|cs|swift|sh|sql|log|patch|diff|lock|pdf|docx|xlsx|pptx|png|jpe?g)\b`)
	folderRe   = regexp.MustCompile(`(?:[\w.@~-]+/)+`)
	// productRe is a name such as Node.js, not a file.
	productRe   = regexp.MustCompile(`^[A-Z]\w*\.js$`)
	clauseRe    = regexp.MustCompile(`[.;!?](?:\s|$)|\n|,? but |, (?:and|then) `)
	forbidRe    = regexp.MustCompile(`(?i)\b(?:do not|don't|never|must not|without)\s+(?:\w+\s+){0,2}?(create|add|write|modif\w+|chang\w+|edit\w*|touch\w*|alter\w*|delet\w+|remov\w+|overwrit\w+)\b(.*)`)
	keepRe      = regexp.MustCompile(`(?i)(.*?)\b(?:(?:is|are) read[- ]only|must (?:stay|remain) (?:unchanged|as (?:it is|they are))|(?:must|should) not be (?:modified|changed|edited|touched|deleted|altered))`)
	testsWordRe = regexp.MustCompile(`(?i)\btests?\b`)
)

// requestFiles are the files a request is about.
type requestFiles struct {
	named     []string // files it names, apart from those it says not to write
	protected []string // files and folders it says must stay as they are
	tests     bool     // it says so of the tests
}

func readRequestFiles(prompt string) requestFiles {
	var r requestFiles
	forbidden := map[string]bool{}
	protect := func(text string) {
		for _, p := range append(fileNameRe.FindAllString(text, -1), folderRe.FindAllString(text, -1)...) {
			r.protected = append(r.protected, path.Clean(p))
		}
		r.tests = r.tests || testsWordRe.MatchString(fileNameRe.ReplaceAllString(text, ""))
	}
	text := urlRe.ReplaceAllString(prompt, " ")
	for _, clause := range clauseRe.Split(text, -1) {
		if m := keepRe.FindStringSubmatch(clause); m != nil {
			protect(m[1])
		} else if m := forbidRe.FindStringSubmatch(clause); m != nil {
			for _, p := range fileNameRe.FindAllString(m[2], -1) {
				forbidden[p] = true
			}
			switch strings.ToLower(m[1]) {
			case "create", "add", "write":
			default:
				protect(m[2])
			}
		}
	}
	for _, p := range fileNameRe.FindAllString(text, -1) {
		if !forbidden[p] && !productRe.MatchString(p) && !slices.Contains(r.named, p) {
			r.named = append(r.named, p)
		}
	}
	return r
}

// protects reports whether the request says that rel must stay as it is.
func (r requestFiles) protects(rel string) bool {
	rel = filepath.ToSlash(rel)
	if r.tests && isTestPath(rel) {
		return true
	}
	return slices.ContainsFunc(r.protected, func(p string) bool {
		return rel == p || strings.HasPrefix(rel, p+"/") || !strings.Contains(p, "/") && path.Base(rel) == p
	})
}

// covers reports whether the request names rel or a folder it is in.
func (r requestFiles) covers(prompt, rel string) bool {
	rel = filepath.ToSlash(rel)
	if strings.Contains(prompt, path.Base(rel)) {
		return true
	}
	for dir := path.Dir(rel); dir != "."; dir = path.Dir(dir) {
		if strings.Contains(prompt, path.Base(dir)) {
			return true
		}
	}
	return false
}

// missingFiles lists files the request names that did not exist when the run
// began and still do not.
func (a *Agent) missingFiles() []string {
	if a.startFiles == nil || a.depth > 0 || a.isPlan() || a.operation != "run" {
		return nil
	}
	now, _, ok := a.Tools.Survey()
	if !ok {
		return nil
	}
	has := func(files map[string]string, rel string) bool {
		if _, ok := files[rel]; ok {
			return true
		}
		for p := range files { // named without its folder
			if path.Base(p) == path.Base(rel) {
				return true
			}
		}
		return false
	}
	var out []string
	for _, p := range a.request.named {
		p, ok := a.inProject(p)
		if !ok || has(a.startFiles, filepath.ToSlash(p)) || has(now, filepath.ToSlash(p)) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(a.Store.Project, p)); err != nil && !slices.Contains(out, p) { // it may be ignored by the survey
			out = append(out, p)
		}
	}
	return out
}

// inProject returns a path the request names relative to the project.
func (a *Agent) inProject(p string) (string, bool) {
	if filepath.IsAbs(p) {
		rel, err := filepath.Rel(a.Store.Project, p)
		if err != nil {
			return "", false
		}
		p = rel
	}
	p = filepath.Clean(p)
	return p, filepath.IsLocal(p)
}

// namedDocuments lists the text documents the request names that were there
// when the run began and are unchanged: what the work can be compared with. A
// document the run changed is the work itself.
func (a *Agent) namedDocuments() []string {
	if a.startFiles == nil {
		return nil
	}
	now, _, ok := a.Tools.Survey()
	if !ok {
		return nil
	}
	var out []string
	add := func(p string) {
		if now[p] == a.startFiles[p] && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	for _, p := range a.request.named {
		p, ok := a.inProject(p)
		p = filepath.ToSlash(p)
		if !ok || !slices.Contains([]string{".md", ".txt", ".rst"}, path.Ext(p)) {
			continue
		}
		if _, exists := a.startFiles[p]; exists {
			add(p)
			continue
		}
		for f := range a.startFiles { // named without its folder
			if strings.HasSuffix(f, "/"+p) {
				add(f)
			}
		}
	}
	slices.Sort(out)
	return out
}

// runFiles are the files a run created, changed and deleted, whatever did it.
type runFiles struct {
	Created  []string `json:"created,omitempty"`
	Modified []string `json:"modified,omitempty"`
	Deleted  []string `json:"deleted,omitempty"`
}

// runFilesMax bounds each list in the run's record.
const runFilesMax = 100

func (a *Agent) filesOfRun() (f runFiles) {
	if a.startFiles == nil || a.Tools == nil {
		return f
	}
	now, _, ok := a.Tools.Survey()
	if !ok {
		return f
	}
	add := func(list *[]string, p string) {
		*list = append(*list, p)
	}
	for p, stamp := range now {
		if old, existed := a.startFiles[p]; !existed {
			add(&f.Created, p)
		} else if old != stamp {
			add(&f.Modified, p)
		}
	}
	for p := range a.startFiles {
		if _, exists := now[p]; !exists {
			add(&f.Deleted, p)
		}
	}
	for _, list := range []*[]string{&f.Created, &f.Modified, &f.Deleted} {
		slices.Sort(*list)
		*list = (*list)[:min(len(*list), runFilesMax)]
	}
	return f
}

// The end of a run's budget is kept for the files still missing: in a logged
// benchmark run 28 of 51 cut-off runs lacked a file the request named, often
// a short one, and naming it in a note did not change the next step.
const (
	finishBlocksMax = 3    // turns refused before the model is left alone
	finishTimeShare = 0.85 // of max_run_seconds
)

// finishingFor returns the missing files when the run is in the last part of
// its budget and calls does nothing about them.
func (a *Agent) finishingFor(ctx context.Context, calls []core.Call) []string {
	if a.finishBlocks >= finishBlocksMax || a.depth > 0 {
		return nil
	}
	n := a.Config.MaxTurns
	late := n >= 10 && a.requestsLeft() <= max(3, n/10)
	if d, ok := ctx.Deadline(); ok && a.Config.MaxRunSeconds > 0 {
		late = late || time.Until(d).Seconds() < float64(a.Config.MaxRunSeconds)*(1-finishTimeShare)
	}
	if !late {
		return nil
	}
	missing := a.missingFiles()
	if len(missing) == 0 || slices.ContainsFunc(calls, func(c core.Call) bool { return callNames(c, missing) }) {
		return nil
	}
	a.finishBlocks++
	a.event("finishing", map[string]any{"missing": missing})
	return missing
}

func callNames(c core.Call, files []string) bool {
	return slices.ContainsFunc(files, func(p string) bool { return strings.Contains(c.Function.Arguments, filepath.Base(p)) })
}

func finishingText(missing []string) string {
	return fmt.Sprintf("Not executed: the run is almost out of budget and these files the request names do not exist yet: %s. Write them now from what you know; a short, honest file is better than none. If a command creates one, name the file in the command. If one is not needed, go on, and say so in your last reply.", strings.Join(missing, ", "))
}

// protectedChange answers the first try to change a file the request says
// must stay as it is. A repeat goes the usual way: the pattern may have
// misread the request.
func (a *Agent) protectedChange(name string, args json.RawMessage) string {
	if !fileChangeTools[name] {
		return ""
	}
	paths, err := a.Tools.MutationPaths(name, args)
	if err != nil {
		return ""
	}
	for _, p := range paths {
		if _, existed := a.startFiles[filepath.ToSlash(p)]; existed && a.request.protects(p) && !a.protectedAsked[p] {
			if a.protectedAsked == nil {
				a.protectedAsked = map[string]bool{}
			}
			a.protectedAsked[p] = true
			return fmt.Sprintf("Not executed: the request says %s must stay as it is. Reach the goal without changing it. Only if the request really asks for this change, repeat the call.", p)
		}
	}
	return ""
}

// fileNotes lists, for the check before a run ends, protected files that
// changed all the same and files nobody asked for.
func (a *Agent) fileNotes() (protected, extra string) {
	f := a.filesOfRun()
	var broken, unasked []string
	for _, p := range append(slices.Clone(f.Modified), f.Deleted...) {
		if a.request.protects(p) && !a.protectedAsked[p] {
			broken = append(broken, p)
		}
	}
	for _, p := range f.Created {
		if !a.request.covers(a.runPrompt, p) {
			unasked = append(unasked, p)
		}
	}
	if len(broken) > 0 {
		protected = "\nThe request says these files must stay as they are, but this run changed or deleted them: " + shortList(broken) + ". Put them back as they were."
	}
	if len(unasked) > 0 {
		extra = "\nThis run created files the request does not name: " + shortList(unasked) + ". Delete the ones that were only helpers."
	}
	return protected, extra
}

func shortList(paths []string) string {
	if len(paths) > 10 {
		return strings.Join(paths[:10], ", ") + fmt.Sprintf(" and %d more", len(paths)-10)
	}
	return strings.Join(paths, ", ")
}
