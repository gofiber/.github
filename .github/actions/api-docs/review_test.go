package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// renderDocs renders a page whose blocks all document one already loaded package.
func renderDocs(markdown []byte, docs packageDocs) ([]byte, error) {
	dir, err := filepath.Abs(docs.dir)
	if err != nil {
		return nil, err
	}
	return generator{packages: map[string]packageDocs{dir: docs}}.render(markdown, dir)
}

// TestDocumentationCompleteness catches additions to packages that opt into complete API coverage.
func TestDocumentationCompleteness(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"func Added() {}", "func (Config) Added() {}", "type Added int"} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			dir := fixture(t)
			docs, err := loadPackage(dir)
			require.NoError(t, err)
			input := "<!-- go:doc-all -->\n<!-- go:doc " + strings.Join(docs.required, " ") + " -->\n<!-- /go:doc -->\n"
			rendered, err := renderDocs([]byte(input), docs)
			require.NoError(t, err)
			require.Equal(t, 1, strings.Count(string(rendered), "KindA Kind = iota"))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "added.go"), []byte("package sample\n"+source+"\n"), 0o600))
			docs, err = loadPackage(dir)
			require.NoError(t, err)
			_, err = renderDocs(rendered, docs)
			require.ErrorIs(t, err, errUndocumentedAPI)
			require.ErrorContains(t, err, "Added")
		})
	}
}

// TestInnerComments retains and sorts comments inside a value without duplicating its doc comment.
func TestInnerComments(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "sample.go", "package sample\n// Settings documents the variable.\nvar Settings = struct{ X, Y int }{\n// first\nX: 1,\n// second\nY: 2,\n}\n", parser.ParseComments)
	require.NoError(t, err)
	groups := innerComments(file.Decls[0], ast.NewCommentMap(fset, file, file.Comments))
	require.Len(t, groups, 2)
	require.Equal(t, "first\n", groups[0].Text())
	require.Equal(t, "second\n", groups[1].Text())
}

// TestPackageMembers exposes interface methods and struct fields without indexing nested fields on the parent.
func TestPackageMembers(t *testing.T) {
	t.Parallel()
	dir := fixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "members.go"), []byte("package sample\ntype API interface { Fetch() string; hidden() }\ntype Nested struct { Value struct { Leaf int } }\ntype Paired struct { First, Second int }\ntype Documented struct {\n\t// Limit caps the retries.\n\t//\n\t// Optional. Default: 3\n\tLimit int\n}\n"), 0o600))
	docs, err := loadPackage(dir)
	require.NoError(t, err)
	out, err := renderDocs([]byte("<!-- go:doc API.Fetch Config.Value Paired.First Paired.Second -->\n<!-- /go:doc -->"), docs)
	require.NoError(t, err)
	require.Contains(t, string(out), "Fetch() string")
	require.Contains(t, string(out), "Value int")
	require.NotContains(t, docs.symbols, "API.hidden")
	require.NotContains(t, docs.symbols, "Nested.Leaf")
	require.Equal(t, 1, strings.Count(string(out), "First, Second int"))
	out, err = renderDocs([]byte("<!-- go:doc Documented.Limit -->\n<!-- /go:doc -->"), docs)
	require.NoError(t, err)
	require.Contains(t, string(out), "```go\n// Limit caps the retries.\n//\n// Optional. Default: 3\nLimit int\n```")
}

// TestPackageMemberShadowing keeps a method reachable when a constraint or a nested type declares the same name.
func TestPackageMemberShadowing(t *testing.T) {
	t.Parallel()
	dir := fixture(t)
	source := "package sample\ntype Set[T interface{ String() string }] struct{ Items []T }\n// String joins the items.\nfunc (s Set[T]) String() string { return \"\" }\ntype Table map[string]struct{ Serve func() }\n// Serve runs the table.\nfunc (t Table) Serve() {}\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "shadow.go"), []byte(source), 0o600))
	docs, err := loadPackage(dir)
	require.NoError(t, err)
	out, err := renderDocs([]byte("<!-- go:doc Set.String Table.Serve -->\n<!-- /go:doc -->"), docs)
	require.NoError(t, err)
	require.Contains(t, string(out), "// String joins the items.\nfunc (s Set[T]) String() string")
	require.Contains(t, string(out), "// Serve runs the table.\nfunc (t Table) Serve()")
}

// TestRenderNearMarkers reports a misspelled marker instead of leaving its block stale.
func TestRenderNearMarkers(t *testing.T) {
	t.Parallel()
	for _, page := range []string{
		"<!-- go:doc Config-->\n<!--/go:doc -->\n",
		"<!-- go:doc-all-->\n",
		"<!-- go:doc -->\n",
		"- item\n  <!--go:doc Config -->\n",
		// Indented markers may sit in a list item, which CommonMark does not read as code.
		"1. Configure:\n\n    <!-- go:doc Other -->\n    stale text\n    <!-- /go:doc -->\n",
		"\t<!-- go:docs Other -->\n",
		" \t<!-- /go:doc -->\n",
	} {
		_, err := (generator{}).render([]byte(page+"<!-- go:doc Config -->\n<!-- /go:doc -->\n"), ".")
		require.ErrorIs(t, err, errMalformedBlocks, page)
	}
}

// TestPackageNameCollisions makes example selection deterministic and rejects ambiguous public names.
func TestPackageNameCollisions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		want     error
		name     string
		source   string
		external string
	}{
		{name: "declaration", source: "package sample\nvar ExampleDouble = 1\n", want: errAmbiguousSymbol},
		{name: "two playable", source: "package sample\nimport \"fmt\"\nfunc ExampleDouble() { fmt.Println(4) }\nfunc helperExample() {}\n", want: errAmbiguousSymbol},
		{name: "two unplayable", source: "package sample\nimport \"fmt\"\nfunc ExampleDouble_unplayable() { fmt.Println(hiddenVar) }\n"},
		{name: "internal unplayable", source: "package sample\nimport \"fmt\"\nfunc ExampleDouble() { fmt.Println(hiddenVar) }\n"},
		{name: "external unplayable", source: "package sample\nimport \"fmt\"\nfunc ExampleDouble() { fmt.Println(4) }\nfunc helperExample() {}\n", external: "package sample_test\nimport \"fmt\"\nfunc ExampleDouble() { fmt.Println(value) }\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := fixture(t)
			name := "internal_test.go"
			if tc.name == "declaration" {
				name = "declaration.go"
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(tc.source), 0o600))
			if tc.external != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "example_test.go"), []byte(tc.external), 0o600))
			}
			docs, err := loadPackage(dir)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, docs.symbols["ExampleDouble"].node)
		})
	}
}

// TestRenderGeneratedMarkers prevents output from making its own markers ambiguous on the next run.
func TestRenderGeneratedMarkers(t *testing.T) {
	t.Parallel()
	for _, marker := range []string{"<!-- go:doc Other -->", "<!-- /go:doc -->"} {
		t.Run(marker, func(t *testing.T) {
			t.Parallel()
			docs := packageDocs{fset: token.NewFileSet(), symbols: map[string]symbolDoc{"Value": {node: ast.NewIdent("Value"), output: marker + "\n"}}}
			_, err := renderDocs([]byte("<!-- go:doc Value -->\n<!-- /go:doc -->"), docs)
			require.ErrorIs(t, err, errGeneratedMarker)
		})
	}
}

// TestRenderMarkerLayout preserves examples of marker syntax and both supported line endings.
func TestRenderMarkerLayout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		prefix string
	}{
		{name: "inline", prefix: "Use <!-- go:doc Missing --> inline.\n"},
		{name: "backticks", prefix: "```markdown\n<!-- go:doc-all -->\n<!-- go:doc Missing -->\n<!-- /go:doc -->\n```\n"},
		{name: "long fence", prefix: "````markdown\n```\n<!-- go:doc Missing -->\n<!-- /go:doc -->\n````\n"},
		{name: "tilde fence", prefix: "~~~markdown\n```\n<!-- go:doc Missing -->\n<!-- /go:doc -->\n~~~\n"},
		{name: "indented code", prefix: "    func main() {}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			docs, err := loadPackage(fixture(t))
			require.NoError(t, err)
			for _, newline := range []string{"\n", "\r\n"} {
				prefix := strings.ReplaceAll(tc.prefix, "\n", newline)
				input := prefix + strings.ReplaceAll("<!-- go:doc Config -->\nold\n<!-- /go:doc -->\n", "\n", newline)
				out, renderErr := renderDocs([]byte(input), docs)
				require.NoError(t, renderErr)
				require.True(t, strings.HasPrefix(string(out), prefix))
				if newline == "\r\n" {
					require.NotContains(t, strings.ReplaceAll(string(out), "\r\n", ""), "\n")
				}
				again, renderErr := renderDocs(out, docs)
				require.NoError(t, renderErr)
				require.Equal(t, out, again)
			}
		})
	}
}

// TestRenderNestedMarkers rejects incomplete nested blocks before any write.
func TestRenderNestedMarkers(t *testing.T) {
	t.Parallel()
	_, err := (generator{}).render([]byte("<!-- go:doc Config -->\n<!-- go:doc Config -->\n<!-- /go:doc -->"), ".")
	require.ErrorIs(t, err, errMalformedBlocks)
}

// TestWriteAtomicErrors leaves the destination and directory intact when replacement fails.
func TestWriteAtomicErrors(t *testing.T) {
	t.Parallel()
	t.Run("missing", func(t *testing.T) {
		t.Parallel()
		require.ErrorIs(t, writeAtomic(filepath.Join(t.TempDir(), "missing.md"), []byte("new")), os.ErrNotExist)
	})
	t.Run("readonly directory", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "linux" {
			// Even root cannot create files in /proc, so this holds on root runners too.
			require.ErrorContains(t, writeAtomic("/proc/version", []byte("new")), "create temp file:")
			return
		}
		if runtime.GOOS == "windows" || os.Getuid() == 0 {
			t.Skip("requires Unix directory permissions")
		}
		dir := t.TempDir()
		path := filepath.Join(dir, "docs.md")
		require.NoError(t, os.WriteFile(path, []byte("original"), 0o600))
		require.NoError(t, os.Chmod(dir, 0o500))
		t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0o700)) })
		require.ErrorContains(t, writeAtomic(path, []byte("new")), "create temp file:")
		original, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, "original", string(original))
	})
}

// TestRenderLiteralBytes keeps tabs inside literals and output while indenting with spaces, and fences survive backticks.
func TestRenderLiteralBytes(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "sample.go", "package sample\nfunc F() {\n\tprintln(`a\tb`)\n}\n", 0)
	require.NoError(t, err)
	docs := packageDocs{fset: fset, symbols: map[string]symbolDoc{"F": {node: file.Decls[0], output: "x\ty\n```\n"}}}
	out, err := renderDocs([]byte("<!-- go:doc F -->\n<!-- /go:doc -->\n"), docs)
	require.NoError(t, err)
	require.Contains(t, string(out), "    println(`a\tb`)")
	require.Contains(t, string(out), "````text\nx\ty\n```\n````\n")
	again, err := renderDocs(out, docs)
	require.NoError(t, err)
	require.Equal(t, string(out), string(again))
}

// TestRenderInlineCodeLine keeps regenerating blocks below a prose line that only looks like a fence.
func TestRenderInlineCodeLine(t *testing.T) {
	t.Parallel()
	docs, err := loadPackage(fixture(t))
	require.NoError(t, err)
	out, err := renderDocs([]byte("```inline``` is prose, not a fence\n<!-- go:doc Config -->\nold\n<!-- /go:doc -->\n"), docs)
	require.NoError(t, err)
	require.NotContains(t, string(out), "old")
}

// TestPrivateKeyedLiterals keeps map and array entries keyed by private constants, but not private struct fields.
func TestPrivateKeyedLiterals(t *testing.T) {
	t.Parallel()
	dir := fixture(t)
	source := "package sample\nimport (\"net/http\"; \"example.test/sample/collections\")\nconst kindC Kind = 2\nvar Names = map[Kind]string{kindC: \"c\", KindB: \"b\"}\n" +
		"var Flags = map[bool]string{true: \"yes\", false: \"no\"}\n" +
		"const hidden = 0\ntype Box struct{ Public, private int }\n" +
		"var Boxed = Box{Public: 1, private: 2}\nvar Nested = map[bool][]*Box{true: {{Public: 3, private: 4}}}\nvar Ref = []any{&map[bool]int{false: 1}}\n" +
		"type Lookup[T any] map[int]T\nvar Looked = Lookup[int]{hidden: 5}\n" +
		"type Rows[T any] []T\ntype Pad int\nvar Rowed = Rows[map[int]int]{{hidden: 6}}\n" +
		"type Outer[U any] Rows[U]\nvar Outed = Outer[map[int]int]{{hidden: 7}}\n" +
		"var Headers = http.Header{\"X\": {hidden: \"h\"}}\nvar Listed = []string{hidden: \"l\"}\n" +
		"type Header http.Header\nvar Local = map[string]Header{\"a\": {\"X\": {hidden: \"m\"}}}\n" +
		"var Imported = collections.Rows[map[int]string]{{hidden: \"i\"}}\n"
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "collections"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "collections", "rows.go"), []byte("package collections\ntype Rows[T any] []T\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "names.go"), []byte(source), 0o600))
	docs, err := loadPackage(dir)
	require.NoError(t, err)
	out, err := renderDocs([]byte("<!-- go:doc Names Flags Boxed Nested Ref Looked Rowed Outed Headers Listed Local Imported DefaultConfig -->\n<!-- /go:doc -->"), docs)
	require.NoError(t, err)
	require.Contains(t, string(out), "map[Kind]string{kindC: \"c\", KindB: \"b\"}")
	require.Contains(t, string(out), "map[bool]string{true: \"yes\", false: \"no\"}")
	require.Contains(t, string(out), "map[bool][]*Box{true: {{Public: 3}}}")
	require.Contains(t, string(out), "Box{Public: 1}")
	require.Contains(t, string(out), "[]any{&map[bool]int{false: 1}}")
	require.Contains(t, string(out), "Lookup[int]{hidden: 5}")
	require.Contains(t, string(out), "Rows[map[int]int]{{hidden: 6}}")
	require.Contains(t, string(out), "Outer[map[int]int]{{hidden: 7}}")
	require.Contains(t, string(out), "http.Header{\"X\": {hidden: \"h\"}}")
	require.Contains(t, string(out), "[]string{hidden: \"l\"}")
	require.Contains(t, string(out), "map[string]Header{\"a\": {\"X\": {hidden: \"m\"}}}")
	require.Contains(t, string(out), "collections.Rows[map[int]string]{{hidden: \"i\"}}")
	require.NotContains(t, string(out), "private")
	require.NotContains(t, string(out), "secret")
}

// TestPrivateFieldNamedLikeValue pins the known limit of telling private fields from keys by name.
func TestPrivateFieldNamedLikeValue(t *testing.T) {
	t.Parallel()
	dir := fixture(t)
	source := "package sample\nconst slot = 0\ntype Cell struct{ Public, slot, other int }\nvar Values = Cell{Public: 1, slot: 2, other: 3}\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cell.go"), []byte(source), 0o600))
	docs, err := loadPackage(dir)
	require.NoError(t, err)
	out, err := renderDocs([]byte("<!-- go:doc Values -->\n<!-- /go:doc -->"), docs)
	require.NoError(t, err)
	require.Contains(t, string(out), "Cell{Public: 1, slot: 2}")
}

// TestRenderRawStringField keeps a field's multi-line raw string tag byte for byte.
func TestRenderRawStringField(t *testing.T) {
	t.Parallel()
	dir := fixture(t)
	source := "package sample\n// Tagged has a two-line tag.\ntype Tagged struct {\n\tField string `json:\"field\"\n    note:\"x\"`\n}\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tagged.go"), []byte(source), 0o600))
	docs, err := loadPackage(dir)
	require.NoError(t, err)
	out, err := renderDocs([]byte("<!-- go:doc Tagged.Field -->\n<!-- /go:doc -->\n"), docs)
	require.NoError(t, err)
	require.Contains(t, string(out), "Field string `json:\"field\"\n    note:\"x\"`")
}

// TestRenderMemberComments keeps a member's trailing comment and a nested struct's indentation.
func TestRenderMemberComments(t *testing.T) {
	t.Parallel()
	dir := fixture(t)
	source := "package sample\n" +
		"// Cookie holds the cookie settings.\n" +
		"type Cookie struct {\n" +
		"\tPath string // e.g. /{id}/x\n" +
		"\tTLS  struct {\n" +
		"\t\tCert string `json:\"cert\"`\n" +
		"\t\tKey  string `json:\"key\"`\n" +
		"\t} `json:\"tls\"`\n" +
		"}\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cookie.go"), []byte(source), 0o600))
	docs, err := loadPackage(dir)
	require.NoError(t, err)
	out, err := renderDocs([]byte("<!-- go:doc Cookie.Path Cookie.TLS -->\n<!-- /go:doc -->"), docs)
	require.NoError(t, err)
	require.Contains(t, string(out), "```go\nPath string // e.g. /{id}/x\n```")
	require.Contains(t, string(out), "TLS struct {\n    Cert string `json:\"cert\"`\n    Key  string `json:\"key\"`\n} `json:\"tls\"`")
}

// TestRenderDamagedBlock regenerates a block whose old body has an unclosed fence.
func TestRenderDamagedBlock(t *testing.T) {
	t.Parallel()
	docs, err := loadPackage(fixture(t))
	require.NoError(t, err)
	out, err := renderDocs([]byte("<!-- go:doc Double -->\n```go\n// stale\n<!-- /go:doc -->\n"), docs)
	require.NoError(t, err)
	require.Contains(t, string(out), "func Double(n int) int")
	require.NotContains(t, string(out), "stale")
}

// TestWriteAtomicSymlink updates a symlinked page's target and keeps the link.
func TestWriteAtomicSymlink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(dir, "shared.md")
	link := filepath.Join(dir, "docs.md")
	require.NoError(t, os.WriteFile(target, []byte("original"), 0o600))
	if err := os.Symlink(target, link); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	require.NoError(t, writeAtomic(link, []byte("new")))
	resolved, err := os.Readlink(link)
	require.NoError(t, err)
	require.Equal(t, target, resolved)
	content, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "new", string(content))
}

// TestExamplesCompile publishes exactly the programs that build, whatever go/doc made of the example.
func TestExamplesCompile(t *testing.T) {
	t.Parallel()
	dir := fixture(t)
	for name, content := range map[string]string{
		"support_test.go": "package sample_test\nconst value = 4\nconst key = \"x\"\ntype lookup map[string]int\n",
		// A repository git cannot read, as in some worktrees, must not fail the build.
		".git/HEAD": "broken\n",
		// The package name differs from the import path, which no path heuristic can know.
		"go-odd/odd.go":             "package plain\nconst Name = \"plain\"\n",
		"internal/hidden/hidden.go": "package hidden\nconst Name = \"hidden\"\n",
		"odd_test.go":               "package sample_test\nimport (\"fmt\"; plain \"example.test/sample/go-odd\"; \"example.test/sample/internal/hidden\")\ntype local struct{}\nfunc ExampleConfig_odd() { fmt.Println(plain.Name, hidden.Name) }\n",
		"keys_test.go": `package sample_test
import (
	"fmt"
	"net/http"
)
func ExampleConfig_import() { fmt.Println(map[string]int{http.MethodGet: 1}) }
func ExampleConfig_const() { fmt.Println(map[string]int{key: 1}) }
func ExampleConfig_local() { k := "x"; fmt.Println(map[string]int{k: 1}) }
`,
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	docs, err := loadPackage(dir)
	require.NoError(t, err)
	for name, want := range map[string]string{
		"ExampleConfig_import": "undefined: http",
		"ExampleConfig_const":  "undefined: key",
		"ExampleConfig_local":  "",
		"ExampleConfig_odd":    "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := renderDocs([]byte("<!-- go:doc "+name+" -->\n<!-- /go:doc -->"), docs)
			if want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, errUnplayableExample)
			require.ErrorContains(t, err, want)
		})
	}
}
