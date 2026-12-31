// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package command_test

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"testing"
)

const (
	regionBegin = "// README:begin"
	regionEnd   = "// README:end"
)

// TestREADMESnippetsMatchExamples keeps the README quick start in step with the
// compiled examples, ignoring indentation, in both directions:
//   - every paragraph of every Go snippet in the README must appear verbatim in
//     one of the example files; the README must have exactly one imports
//     snippet, holding only imports, which must be exactly the examples'
//     imports (apart from the memstore test stand-in);
//   - every paragraph between README:begin and README:end markers in the example
//     files must appear verbatim in the README, so a deletion is caught too.
//
// The README and the kurrentdb example live outside the core module, so the
// test is skipped when core is tested on its own (e.g. from the module cache).
func TestREADMESnippetsMatchExamples(t *testing.T) {
	if _, err := os.Stat("../../README.md"); errors.Is(err, fs.ErrNotExist) {
		t.Skip("not in a full repository checkout: ../../README.md is missing")
	}
	readme := readFile(t, "../../README.md")
	exampleFiles := []string{
		readFile(t, "example_test.go"),
		readFile(t, "../../kurrentdb/example_test.go"),
	}
	examples := make([]string, len(exampleFiles))
	for i, file := range exampleFiles {
		examples[i] = normalize(file)
	}

	importBlocks := 0
	for _, block := range goBlocks(readme) {
		if strings.HasPrefix(block, "import") {
			importBlocks++
			source := "package readme\n" + block
			readmeOnlyImports(t, source)
			readmeImports := imports(t, "README.md", source)
			exampleImports := map[string]bool{}
			for i, file := range exampleFiles {
				for spec := range imports(t, fmt.Sprintf("example %d", i), file) {
					// memstore stands in for the KurrentDB store in the examples.
					if !strings.Contains(spec, "/core/test/") {
						exampleImports[spec] = true
					}
				}
			}
			for spec := range exampleImports {
				if !readmeImports[spec] {
					t.Errorf("import used by the example tests is missing from the README: %s", spec)
				}
			}
			for spec := range readmeImports {
				if !exampleImports[spec] {
					t.Errorf("README import not used by the example tests: %s", spec)
				}
			}
			continue
		}
		for _, paragraph := range paragraphs(block) {
			if !containsAny(examples, normalize(paragraph)) {
				t.Errorf("README snippet not found in the example tests:\n%s", paragraph)
			}
		}
	}

	if importBlocks != 1 {
		t.Errorf("README has %d Go import snippets, want exactly 1", importBlocks)
	}

	normalizedReadme := normalize(readme)
	for _, file := range exampleFiles {
		for _, region := range regions(t, file) {
			for _, paragraph := range paragraphs(region) {
				if !strings.Contains(normalizedReadme, normalize(paragraph)) {
					t.Errorf("example code not found in the README:\n%s", paragraph)
				}
			}
		}
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return string(data)
}

// imports returns the import specs of Go source, as "name path" or "path".
func imports(t *testing.T, name, source string) map[string]bool {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), name, source, parser.ImportsOnly)
	if err != nil {
		t.Fatalf("parsing imports of %s: %v", name, err)
	}
	specs := map[string]bool{}
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			t.Fatalf("parsing imports of %s: %v", name, err)
		}
		if spec.Name != nil {
			path = spec.Name.Name + " " + path
		}
		specs[path] = true
	}
	return specs
}

// readmeOnlyImports fails unless the README imports snippet holds nothing but
// import declarations, since nothing else in that snippet is checked.
func readmeOnlyImports(t *testing.T, source string) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "README.md", source, 0)
	if err != nil {
		t.Fatalf("parsing the README imports snippet: %v", err)
	}
	for _, decl := range file.Decls {
		if gen, ok := decl.(*ast.GenDecl); !ok || gen.Tok != token.IMPORT {
			// Line 1 is the package clause added in front of the snippet.
			t.Errorf("README imports snippet has a non-import declaration on its line %d", fset.Position(decl.Pos()).Line-1)
		}
	}
}

// goBlocks returns the contents of the ```go fenced blocks in a Markdown text.
func goBlocks(markdown string) []string {
	var blocks []string
	for _, part := range strings.Split(markdown, "```go\n")[1:] {
		block, _, _ := strings.Cut(part, "```")
		blocks = append(blocks, strings.TrimSpace(block))
	}
	return blocks
}

// regions returns the code between README:begin and README:end marker lines.
func regions(t *testing.T, source string) []string {
	t.Helper()
	var (
		result  []string
		current []string
		inside  bool
	)
	for _, line := range strings.Split(source, "\n") {
		switch strings.TrimSpace(line) {
		case regionBegin:
			if inside {
				t.Fatalf("nested %s", regionBegin)
			}
			inside, current = true, nil
		case regionEnd:
			if !inside {
				t.Fatalf("%s without %s", regionEnd, regionBegin)
			}
			inside = false
			result = append(result, strings.Join(current, "\n"))
		default:
			if inside {
				current = append(current, line)
			}
		}
	}
	if inside {
		t.Fatalf("%s without %s", regionBegin, regionEnd)
	}
	return result
}

// paragraphs splits code on blank lines, dropping empty paragraphs.
func paragraphs(code string) []string {
	var result []string
	for _, paragraph := range strings.Split(code, "\n\n") {
		if strings.TrimSpace(paragraph) != "" {
			result = append(result, paragraph)
		}
	}
	return result
}

func containsAny(texts []string, want string) bool {
	for _, text := range texts {
		if strings.Contains(text, want) {
			return true
		}
	}
	return false
}

// normalize trims each line and wraps the result in newlines, so that
// strings.Contains matches whole lines regardless of indentation.
func normalize(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(line)
	}
	return "\n" + strings.Join(lines, "\n") + "\n"
}
