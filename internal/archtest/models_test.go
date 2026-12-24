package archtest

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// modelLiterals are the model names that may not appear in gtrain's
// product code: every model comes from the model configuration
// (config/models.yaml, internal/modelcfg). The list lives here, in a test,
// and nowhere in product code.
var modelLiterals = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bgpt-\d`),
	regexp.MustCompile(`(?i)gemini-`),
	regexp.MustCompile(`(?i)claude-`),
	regexp.MustCompile(`(?i)\b(opus|sonnet|haiku|fable)\b`),
	regexp.MustCompile(`(?i)\b(sol|astra|neon|terra|carbon)\b`),
}

// TestNoModelLiteralsInProductCode fails when a non-test Go file names a
// model (code, strings and comments alike).
func TestNoModelLiteralsInProductCode(t *testing.T) {
	root := filepath.Join("..", "..")
	var hits []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "testdata", "bin", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(data), "\n") {
			for _, re := range modelLiterals {
				if m := re.FindString(line); m != "" {
					rel, _ := filepath.Rel(root, p)
					hits = append(hits, rel+":"+strconv.Itoa(i+1)+": "+m+": "+strings.TrimSpace(line))
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) > 0 {
		t.Fatalf("model names in product code (move them to config/models.yaml):\n%s", strings.Join(hits, "\n"))
	}
}

// TestModelLiteralPatternsCatch keeps the patterns honest: each known
// literal form is caught, and gtrain's own words are not.
func TestModelLiteralPatternsCatch(t *testing.T) {
	caught := func(s string) bool {
		for _, re := range modelLiterals {
			if re.MatchString(s) {
				return true
			}
		}
		return false
	}
	for _, s := range []string{`"gpt-6.3-astra"`, `"gemini-4-neon-high"`, `"claude-opus-5-5"`, `Model: "opus"`, `"sonnet"`, `"haiku"`, `"sol"`, `"astra"`, `"neon"`, `// GPT-6.2 Sol`} {
		if !caught(s) {
			t.Errorf("pattern list misses %s", s)
		}
	}
	for _, s := range []string{`runner.Claude`, `"codex"`, `"agy"`, `~/.gemini`, `gpt-?\d`, `solve`, `console`, `resolve`} {
		if caught(s) {
			t.Errorf("pattern list flags %s", s)
		}
	}
}
