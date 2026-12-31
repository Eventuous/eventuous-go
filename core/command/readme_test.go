// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package command_test

import (
	"os"
	"strings"
	"testing"
)

// TestREADMESnippetsMatchExamples keeps the README quick start in step with the
// compiled examples: every paragraph of every Go snippet in the README must
// appear verbatim (ignoring indentation) in one of the example files.
func TestREADMESnippetsMatchExamples(t *testing.T) {
	readme := readFile(t, "../../README.md")
	examples := []string{
		normalize(readFile(t, "example_test.go")),
		normalize(readFile(t, "../../kurrentdb/example_test.go")),
	}

	for _, block := range goBlocks(readme) {
		// The imports block lists the union of both examples' imports.
		if strings.HasPrefix(block, "import (") {
			continue
		}
		for _, paragraph := range strings.Split(block, "\n\n") {
			want := normalize(paragraph)
			if strings.TrimSpace(want) == "" {
				continue
			}
			found := false
			for _, example := range examples {
				if strings.Contains(example, want) {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("README snippet not found in the example tests:\n%s", paragraph)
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

// normalize trims each line and wraps the result in newlines, so that
// strings.Contains matches whole lines regardless of indentation.
func normalize(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(line)
	}
	return "\n" + strings.Join(lines, "\n") + "\n"
}
