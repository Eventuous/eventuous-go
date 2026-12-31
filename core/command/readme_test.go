// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package command_test

import (
	"errors"
	"io/fs"
	"os"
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
//     one of the example files, and every import line in one of their imports;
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

	for _, block := range goBlocks(readme) {
		if imports, ok := strings.CutPrefix(block, "import ("); ok {
			for _, line := range strings.Split(strings.TrimSuffix(imports, ")"), "\n") {
				if want := normalize(line); strings.TrimSpace(want) != "" && !containsAny(examples, want) {
					t.Errorf("README import not found in the example tests: %s", strings.TrimSpace(line))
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
