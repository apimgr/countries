package server

import (
	"bytes"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/tdewolff/parse/v2"
	"github.com/tdewolff/parse/v2/css"
)

var (
	cssClassPattern = regexp.MustCompile(`\.[A-Za-z_][A-Za-z0-9_-]*`)
	cssIDPattern    = regexp.MustCompile(`#[-_A-Za-z][-_A-Za-z0-9]*`)
	cssTypePattern  = regexp.MustCompile(`(^|[>+~\s])([A-Za-z][A-Za-z0-9-]*)\s*$`)
	cssLiteralColor = regexp.MustCompile(`(?i)(#[0-9a-f]{3,8}\b|\b(?:rgb|rgba|hsl|hsla|oklch|oklab)\s*\(|\b(?:red|blue|black|white|gray|grey|green|orange|purple|yellow)\b)`)
	cssLiteralSize  = regexp.MustCompile(`(?i)(?:^|\s)(?:-?(?:\d*\.)?\d+)(?:px|rem|em|vh|vw|dvh|dvw|ch|%)\b`)
	cssLayerBlock   = regexp.MustCompile(`@layer\s+([a-z-]+)\s*\{`)
)

func TestEmbeddedCSSArchitecture(t *testing.T) {
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	projectRoot := filepath.Clean(filepath.Join(root, "../.."))
	ai, err := os.ReadFile(filepath.Join(projectRoot, "AI.md"))
	if err != nil {
		t.Fatalf("read AI.md CSS catalog: %v", err)
	}
	allowedClasses := cssCatalogClasses(string(ai))
	idea, err := os.ReadFile(filepath.Join(projectRoot, "IDEA.md"))
	if err != nil {
		t.Fatalf("read IDEA.md UI component catalog: %v", err)
	}
	for class := range ideaComponentClasses(string(idea)) {
		allowedClasses[class] = struct{}{}
	}
	files := make([]string, 0)
	err = fs.WalkDir(staticFS, "static/css", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".css") {
			return nil
		}
		base := filepath.Base(path)
		if base == "swagger-theme.css" || base == "graphql-theme.css" {
			return nil
		}
		files = append(files, path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no embedded project CSS files found")
	}
	for _, name := range files {
		name := name
		t.Run(name, func(t *testing.T) {
			contents, err := fs.ReadFile(staticFS, name)
			if err != nil {
				t.Fatal(err)
			}
			lintEmbeddedCSS(t, name, contents, allowedClasses)
		})
	}
}

func TestCSSLayerOwnership(t *testing.T) {
	for file, allowed := range map[string]map[string]struct{}{
		"static/css/common.css":     {"reset": {}, "tokens": {}, "base": {}, "utilities": {}},
		"static/css/components.css": {"components": {}},
		"static/css/public.css":     {"pages": {}},
	} {
		contents, err := fs.ReadFile(staticFS, file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		if file == "static/css/common.css" && !strings.HasPrefix(string(contents), "@layer reset, tokens, base, components, pages, utilities;") {
			t.Errorf("%s must declare the AI.md cascade layer order first", file)
		}
		for _, match := range cssLayerBlock.FindAllSubmatch(contents, -1) {
			layer := string(match[1])
			if _, ok := allowed[layer]; !ok {
				t.Errorf("%s contains rules in the %q layer", file, layer)
			}
		}
		if file == "static/css/public.css" && strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(string(contents)), "@layer pages {"), "}")) != "" {
			t.Errorf("%s may contain page placement rules only", file)
		}
	}
}

func cssCatalogClasses(ai string) map[string]struct{} {
	classes := make(map[string]struct{})
	start := strings.Index(ai, "## CSS System (the one definition)")
	end := strings.Index(ai, "## CSS — Font Family Variables")
	if start < 0 || end <= start {
		return classes
	}
	catalog := ai[start:end]
	var permitted strings.Builder
	for _, line := range strings.Split(catalog, "\n") {
		if !strings.Contains(line, "WRONG") {
			permitted.WriteString(line)
			permitted.WriteByte('\n')
		}
	}
	for _, match := range cssClassPattern.FindAllString(permitted.String(), -1) {
		classes[strings.TrimPrefix(match, ".")] = struct{}{}
	}
	// The class is documented before the CSS catalog section in AI.md.
	classes["panel--wide"] = struct{}{}
	for _, base := range []string{"mt", "mb", "gap"} {
		for _, size := range []string{"0", "1", "2", "3", "4", "6", "8"} {
			classes[base+"-"+size] = struct{}{}
		}
	}
	for block, variants := range map[string][]string{
		"btn":         {"primary", "secondary", "danger", "ghost", "icon", "block", "sm", "lg", "xl"},
		"input":       {"sm", "lg"},
		"toggle":      {"sm", "lg"},
		"tile":        {"sm", "lg", "xl"},
		"data-table":  {"sm"},
		"icon":        {"sm", "lg", "xl"},
		"site-banner": {"info", "warning", "error", "success"},
		"alert":       {"info", "success", "warning", "error"},
		"badge":       {"ok", "warning", "error", "info", "neutral", "sm", "lg"},
		"toast":       {"success", "info", "warning", "error"},
	} {
		for _, variant := range variants {
			classes[block+"-"+variant] = struct{}{}
		}
	}
	return classes
}

func lintEmbeddedCSS(t *testing.T, name string, source []byte, allowedClasses map[string]struct{}) {
	t.Helper()
	p := css.NewParser(parse.NewInput(bytes.NewReader(source)), false)
	layers := make([]string, 0, 4)
	activeLayer := ""
	selector := ""
	var violations []string
	for {
		grammar, _, data := p.Next()
		switch grammar {
		case css.ErrorGrammar:
			if parseErr := p.Err(); parseErr != nil && parseErr != io.EOF {
				violations = append(violations, "CSS parse error: "+parseErr.Error())
			}
			goto done
		case css.BeginAtRuleGrammar:
			params := strings.TrimSpace(stringTokens(p.Values()))
			atRule := strings.ToLower(strings.TrimSpace(string(data) + " " + params))
			layers = append(layers, "")
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(string(data))), "@layer") {
				name := strings.Fields(params)
				if len(name) > 0 {
					layers[len(layers)-1] = name[0]
				}
			}
			if strings.Contains(atRule, "print") {
				layers[len(layers)-1] = "@media print"
			} else if strings.Contains(atRule, "prefers-reduced-motion") {
				layers[len(layers)-1] = "@media prefers-reduced-motion"
			}
		case css.EndAtRuleGrammar:
			if len(layers) > 0 {
				layers = layers[:len(layers)-1]
			}
		case css.BeginRulesetGrammar:
			selector = stringTokens(p.Values())
			activeLayer = ""
			for _, layer := range layers {
				if layer != "" {
					activeLayer = layer
				}
			}
			if activeLayer == "" {
				violations = append(violations, "unlayered rule: "+selector)
			}
			if strings.Contains(selector, "#") {
				for _, match := range cssIDPattern.FindAllString(selector, -1) {
					violations = append(violations, "ID selector "+match+" in "+selector)
				}
			}
			for _, match := range cssClassPattern.FindAllString(selector, -1) {
				class := strings.TrimPrefix(match, ".")
				if strings.HasPrefix(class, "page-") {
					continue
				}
				if !cssClassAllowed(class, allowedClasses) {
					violations = append(violations, "class is absent from the AI.md catalog: ."+class)
				}
			}
			for _, part := range strings.Split(selector, ",") {
				if activeLayer == "components" && cssSpecificityExceeds(cssSpecificity(part), [3]int{0, 4, 1}) {
					violations = append(violations, "components selector exceeds (0,4,1): "+strings.TrimSpace(part))
				}
				if badForeignElementDescendant(part) {
					violations = append(violations, "bare element subject under a generic or foreign component: "+strings.TrimSpace(part))
				}
			}
		case css.DeclarationGrammar, css.CustomPropertyGrammar:
			property := strings.ToLower(strings.TrimSpace(string(data)))
			value := stringTokens(p.Values())
			if strings.Contains(value, "!") && strings.Contains(strings.ToLower(value), "!important") {
				if !allowedImportantContext(layers) {
					violations = append(violations, "!important outside print/reduced-motion utilities: "+selector)
				}
			}
			if activeLayer != "tokens" && !strings.HasPrefix(property, "--") {
				if cssLiteralColor.MatchString(value) {
					violations = append(violations, "literal color outside tokens in "+property+": "+value)
				}
				if cssTokenBoundProperty(property) && cssLiteralSize.MatchString(value) {
					violations = append(violations, "literal size outside tokens in "+property+": "+value)
				}
			}
			if property == "inset" && strings.TrimSpace(value) == "0" {
				violations = append(violations, "inset: 0 must use inset-block and inset-inline")
			}
			if physicalLogicalProperty(property) {
				violations = append(violations, "physical directional property "+property)
			}
			if (property == "text-align" || property == "float" || property == "clear") && (strings.Contains(value, "left") || strings.Contains(value, "right")) {
				violations = append(violations, "physical directional value in "+property+": "+value)
			}
		}
	}
done:
	if len(violations) != 0 {
		t.Errorf("CSS architecture violations in %s:\n  %s", name, strings.Join(violations, "\n  "))
	}
}

func ideaComponentClasses(idea string) map[string]struct{} {
	classes := make(map[string]struct{})
	start := strings.Index(idea, "### UI components")
	if start < 0 {
		return classes
	}
	end := strings.Index(idea[start+len("### UI components"):], "\n## ")
	if end >= 0 {
		end += start + len("### UI components")
	} else {
		end = len(idea)
	}
	section := idea[start:end]
	for _, match := range cssClassPattern.FindAllString(section, -1) {
		classes[strings.TrimPrefix(match, ".")] = struct{}{}
	}
	for _, match := range regexp.MustCompile(`\.([A-Za-z_][A-Za-z0-9_-]*\*)`).FindAllStringSubmatch(section, -1) {
		classes[match[1]] = struct{}{}
	}
	return classes
}

func cssClassAllowed(class string, allowed map[string]struct{}) bool {
	if _, exists := allowed[class]; exists {
		return true
	}
	for pattern := range allowed {
		if strings.HasSuffix(pattern, "*") && strings.HasPrefix(class, strings.TrimSuffix(pattern, "*")) {
			return true
		}
	}
	return false
}

func cssSpecificityExceeds(actual, maximum [3]int) bool {
	for index := range actual {
		if actual[index] != maximum[index] {
			return actual[index] > maximum[index]
		}
	}
	return false
}

func stringTokens(tokens []css.Token) string {
	var result strings.Builder
	for _, token := range tokens {
		result.Write(token.Data)
	}
	return result.String()
}

func cssTokenBoundProperty(property string) bool {
	return property == "font-size" || property == "margin" || strings.HasPrefix(property, "margin-") || property == "padding" || strings.HasPrefix(property, "padding-") || property == "gap" || property == "row-gap" || property == "column-gap" || property == "border-radius"
}

func physicalLogicalProperty(property string) bool {
	if property == "overflow-x" || property == "overflow-y" {
		return false
	}
	for _, physical := range []string{"left", "right", "top", "bottom"} {
		if property == physical || strings.HasSuffix(property, "-"+physical) || strings.HasPrefix(property, physical+"-") {
			return true
		}
	}
	return false
}

func allowedImportantContext(layers []string) bool {
	inUtilities := false
	inAllowedMedia := false
	for _, layer := range layers {
		if layer == "utilities" {
			inUtilities = true
		}
		if layer == "@media print" || layer == "@media prefers-reduced-motion" {
			inAllowedMedia = true
		}
	}
	return inUtilities && inAllowedMedia
}

func cssSpecificity(selector string) [3]int {
	selector = regexp.MustCompile(`\[[^]]*\]|::[A-Za-z-]+`).ReplaceAllString(selector, " ")
	ids := len(cssIDPattern.FindAllString(selector, -1))
	classes := len(cssClassPattern.FindAllString(selector, -1)) + len(regexp.MustCompile(`:[A-Za-z-]+`).FindAllString(selector, -1)) + len(regexp.MustCompile(`\[[^]]*\]`).FindAllString(selector, -1))
	selector = cssIDPattern.ReplaceAllString(selector, " ")
	selector = cssClassPattern.ReplaceAllString(selector, " ")
	selector = regexp.MustCompile(`:[A-Za-z-]+(?:\([^)]*\))?`).ReplaceAllString(selector, " ")
	types := 0
	for _, part := range regexp.MustCompile(`[>+~\s]+`).Split(selector, -1) {
		part = strings.TrimSpace(part)
		if part == "" || part == "*" {
			continue
		}
		if match := cssTypePattern.FindStringSubmatch(part); len(match) == 3 {
			types++
		}
	}
	return [3]int{ids, classes, types}
}

func badForeignElementDescendant(selector string) bool {
	selector = strings.TrimSpace(selector)
	parts := regexp.MustCompile(`\s+`).Split(selector, -1)
	if len(parts) < 2 {
		return false
	}
	subject := strings.TrimSpace(parts[len(parts)-1])
	if !regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]*(?:$|[:[])`).MatchString(subject) {
		return false
	}
	parent := strings.TrimSpace(parts[len(parts)-2])
	if parent == ">" || parent == "+" || parent == "~" {
		if len(parts) < 3 {
			return false
		}
		parent = strings.TrimSpace(parts[len(parts)-3])
	}
	if !strings.HasPrefix(parent, ".") {
		return false
	}
	for _, allowed := range []string{".info-list dt", ".info-list dd", ".data-table th", ".data-table td", ".data-table-sm th", ".data-table-sm td", ".toggle input", ".toggle label", ".stats-grid dd"} {
		if strings.HasPrefix(selector, allowed) {
			return false
		}
	}
	return true
}
