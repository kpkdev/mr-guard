package ast

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	sitter "github.com/smacker/go-tree-sitter"
	"github.com/smacker/go-tree-sitter/html"
	"github.com/smacker/go-tree-sitter/java"
	"github.com/smacker/go-tree-sitter/kotlin"
)

// Engine parses one file at a time. It is deliberately not safe for concurrent
// use: tree-sitter parsers carry state, and scanning is fast enough to stay
// serial while the model calls run in parallel.
type Engine struct {
	parser *sitter.Parser
}

func NewEngine() *Engine {
	return &Engine{parser: sitter.NewParser()}
}

func (e *Engine) GetLanguageByFileExtension(ext string) (*sitter.Language, error) {
	switch strings.ToLower(ext) {
	case ".kt", ".kts":
		return kotlin.GetLanguage(), nil
	case ".java":
		return java.GetLanguage(), nil
	case ".xml":
		return html.GetLanguage(), nil
	default:
		return nil, fmt.Errorf("unsupported file extension: %s", ext)
	}
}

// ParseFile reads a file from disk and parses it into a Tree-sitter tree
func (e *Engine) ParseFile(filePath string) (*sitter.Tree, []byte, *sitter.Language, error) {
	content, err := os.ReadFile(filePath)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to read file %s: %w", filePath, err)
	}
	return e.ParseBytes(filePath, content)
}

// ParseBytes parses in-memory bytes, using the file path extension to resolve grammar
func (e *Engine) ParseBytes(filePath string, content []byte) (*sitter.Tree, []byte, *sitter.Language, error) {
	ext := filepath.Ext(filePath)
	lang, err := e.GetLanguageByFileExtension(ext)
	if err != nil {
		return nil, nil, nil, err
	}

	parseInput := content
	if strings.EqualFold(ext, ".xml") {
		parseInput = stripXMLProlog(content)
	}

	e.parser.SetLanguage(lang)
	tree, err := e.parser.ParseCtx(context.Background(), nil, parseInput)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to parse AST for %s: %w", filePath, err)
	}

	return tree, content, lang, nil
}

var xmlPrologRe = regexp.MustCompile(`(?s)^\s*<\?xml[^>]*\?>`)

// stripXMLProlog blanks the <?xml ... ?> declaration before handing XML to the
// HTML grammar, which otherwise starts every file with an ERROR node. Byte
// offsets and line numbers are preserved so diagnostics still point at the
// original source.
func stripXMLProlog(content []byte) []byte {
	loc := xmlPrologRe.FindIndex(content)
	if loc == nil {
		return content
	}
	out := make([]byte, len(content))
	copy(out, content)
	for i := loc[0]; i < loc[1]; i++ {
		if out[i] != '\n' && out[i] != '\r' {
			out[i] = ' '
		}
	}
	return out
}
