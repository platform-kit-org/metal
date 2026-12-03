package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

// TestReleaseLdflagsNameVariables: the release build stamps the version
// with -X main.version=<tag> (.goreleaser.yaml). The linker ignores a -X
// that names no variable, so a renamed variable left each release at "dev"
// and no test failed. Each -X of the build of pk-metal names a string
// variable of this package, and the version is one of them.
func TestReleaseLdflagsNameVariables(t *testing.T) {
	data, err := os.ReadFile("../../.goreleaser.yaml")
	require.NoError(t, err)
	var cfg struct {
		Builds []struct {
			Main    string   `yaml:"main"`
			Ldflags []string `yaml:"ldflags"`
		} `yaml:"builds"`
	}
	require.NoError(t, yaml.Unmarshal(data, &cfg))

	vars := stringVars(t)
	x := regexp.MustCompile(`-X\s+main\.(\w+)=(\{\{[^}]*\}\}|\S+)`)
	found := false
	for _, b := range cfg.Builds {
		if b.Main != "./cmd/pk-metal" {
			continue
		}
		found = true
		var stamped []string
		for _, flags := range b.Ldflags {
			for _, m := range x.FindAllStringSubmatch(flags, -1) {
				assert.Contains(t, vars, m[1], "-X main.%s names no string variable of cmd/pk-metal", m[1])
				stamped = append(stamped, m[1])
				if m[1] == "version" {
					assert.Equal(t, "{{.Tag}}", regexp.MustCompile(`\s`).ReplaceAllString(m[2], ""), "pk-metal version prints the tag of the release")
				}
			}
		}
		assert.Contains(t, stamped, "version", "the release build stamps the version")
	}
	require.True(t, found, ".goreleaser.yaml builds ./cmd/pk-metal")
}

// stringVars lists the package-level variables of this package that have a
// string value.
func stringVars(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	var out []string
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		require.NoError(t, err)
		for _, decl := range f.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.VAR {
				continue
			}
			for _, spec := range gen.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if i < len(vs.Values) {
						if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							out = append(out, name.Name)
						}
					} else if id, ok := vs.Type.(*ast.Ident); ok && id.Name == "string" {
						out = append(out, name.Name)
					}
				}
			}
		}
	}
	return out
}
