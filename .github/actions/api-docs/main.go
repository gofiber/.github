// Command genapidocs updates marked Markdown blocks from Go declarations and examples.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/doc"
	"go/parser"
	"go/printer"
	"go/scanner"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var (
	errNoBlocks          = errors.New("no go:doc blocks found")
	errMalformedBlocks   = errors.New("unbalanced or malformed go:doc blocks")
	errUnknownSymbol     = errors.New("unknown exported declaration or example")
	errUnplayableExample = errors.New("example is not a standalone program")
	errAmbiguousSymbol   = errors.New("ambiguous declaration or example name")
	errGeneratedMarker   = errors.New("generated text contains a go:doc marker")
	errUndocumentedAPI   = errors.New("exported declarations are not documented")
	fencePattern         = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
	packageMarker        = regexp.MustCompile(`^<!-- go:doc-package (\S+) -->$`)
	nearMarker           = regexp.MustCompile(`^<!--\s*/?go:doc`)
)

type packageDocs struct {
	symbols  map[string]symbolDoc
	fset     *token.FileSet
	dir      string
	required []string
}

type symbolDoc struct {
	node        ast.Node
	text        string
	output      string
	comments    []*ast.CommentGroup
	example     bool
	unordered   bool
	emptyOutput bool
	fragment    bool
}

// generator caches packages, because several pages or blocks can document the same one.
type generator struct {
	packages map[string]packageDocs
}

func main() {
	roots := os.Args[1:]
	if len(roots) == 0 {
		roots = []string{"."}
	}
	if err := run(roots); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// run regenerates every page with go:doc blocks below roots and reports all broken pages at once.
func run(roots []string) error {
	gen := generator{packages: map[string]packageDocs{}}
	var failures []error
	found := false
	for _, root := range roots {
		pages, err := findPages(root)
		if err != nil {
			return err
		}
		for _, page := range pages {
			documented, err := gen.generate(page)
			found = found || documented
			if err != nil {
				failures = append(failures, fmt.Errorf("%s: %w", page, err))
			}
		}
	}
	if len(failures) == 0 && !found {
		// A check that looked at nothing must not pass.
		return fmt.Errorf("%w below %s", errNoBlocks, strings.Join(roots, ", "))
	}
	return errors.Join(failures...)
}

// findPages lists the Markdown files below root, without the directories the go command ignores as well.
func findPages(root string) ([]string, error) {
	var pages []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error { //nolint:gosec // The caller names the directories to search.
		if err != nil {
			return err
		}
		name := entry.Name()
		if entry.IsDir() {
			if path != root && (strings.HasPrefix(name, ".") || slices.Contains([]string{"node_modules", "testdata", "vendor"}, name)) {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(name, ".md") {
			pages = append(pages, path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk %s: %w", root, err)
	}
	return pages, nil
}

// generate validates all blocks before replacing a page and reports whether the page has any.
func (g generator) generate(page string) (bool, error) {
	markdown, err := os.ReadFile(page) //nolint:gosec // The page was found below a directory the caller named.
	if err != nil {
		return false, fmt.Errorf("read documentation: %w", err)
	}
	if !bytes.Contains(markdown, []byte("go:doc")) {
		return false, nil
	}
	rendered, err := g.render(markdown, filepath.Dir(page))
	if err != nil || rendered == nil {
		return false, err
	}
	if bytes.Equal(markdown, rendered) {
		return true, nil
	}
	if err := writeAtomic(page, rendered); err != nil {
		return true, fmt.Errorf("write documentation: %w", err)
	}
	return true, nil
}

// load returns the package in dir, from the cache when another block already used it.
func (g generator) load(dir string) (packageDocs, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return packageDocs{}, fmt.Errorf("package directory: %w", err)
	}
	if docs, ok := g.packages[dir]; ok {
		return docs, nil
	}
	docs, err := loadPackage(dir)
	if err != nil {
		return packageDocs{}, err
	}
	g.packages[dir] = docs
	return docs, nil
}

// writeAtomic replaces path via a sibling temp file so an interrupted write never truncates the page.
func writeAtomic(path string, data []byte) error {
	// Write through a symlinked page so the shared target is updated instead of the link replaced.
	path, err := filepath.EvalSymlinks(path)
	var info os.FileInfo
	if err == nil {
		info, err = os.Stat(path)
	}
	if err != nil {
		return fmt.Errorf("stat: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".genapidocs-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // Already renamed on success; best-effort cleanup otherwise.
	_, err = tmp.Write(data)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), info.Mode().Perm())
	}
	if err != nil {
		return fmt.Errorf("prepare temp file: %w", err)
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("replace: %w", err)
	}
	return nil
}

// loadPackage uses the Go tool's file selection under one fixed build context,
// so a page comes out the same on every machine that generates or checks it.
func loadPackage(dir string) (packageDocs, error) {
	// -find skips dependency resolution; only the package's own file lists are needed.
	cmd := exec.Command("go", "list", "-find", "-json=Dir,ImportPath,GoFiles,CgoFiles,TestGoFiles,XTestGoFiles", ".")
	cmd.Dir = dir
	// go list only selects files, so cgo needs no C compiler here.
	// GOENV=off keeps `go env -w` values from refilling the emptied GOFLAGS and GOEXPERIMENT, which pick build tags.
	// GOWORK=off lists a nested module that the workspace leaves out.
	cmd.Env = append(os.Environ(), "GOENV=off", "GOWORK=off", "GOFLAGS=", "GOEXPERIMENT=", "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return packageDocs{}, fmt.Errorf("go list in %s: %s: %w", dir, strings.TrimSpace(stderr.String()), err)
	}
	var info build.Package
	if err = json.Unmarshal(output, &info); err != nil {
		return packageDocs{}, fmt.Errorf("decode go list: %w", err)
	}
	fset := token.NewFileSet()
	names := slices.Concat(info.GoFiles, info.CgoFiles, info.TestGoFiles, info.XTestGoFiles)
	files := make([]*ast.File, 0, len(names))
	var tests, sources []*ast.File
	// Built before go/doc filters the AST, so comments of removed unexported nodes stay unreachable.
	commentMap := ast.CommentMap{}
	for _, name := range names {
		file, parseErr := parser.ParseFile(fset, filepath.Join(info.Dir, name), nil, parser.ParseComments)
		if parseErr != nil {
			return packageDocs{}, fmt.Errorf("parse %s: %w", name, parseErr)
		}
		files = append(files, file)
		if strings.HasSuffix(name, "_test.go") {
			tests = append(tests, file)
			continue
		}
		sources = append(sources, file)
		maps.Copy(commentMap, ast.NewCommentMap(fset, file, file.Comments))
	}
	shielded := shieldEntryKeys(sources)
	examples := doc.Examples(tests...)
	pkg, err := doc.NewFromFiles(fset, files, info.ImportPath)
	if err != nil {
		return packageDocs{}, fmt.Errorf("extract package documentation: %w", err)
	}
	symbols := make(map[string]symbolDoc)
	values := slices.Concat(pkg.Consts, pkg.Vars)
	functions := slices.Clone(pkg.Funcs)
	for _, typ := range pkg.Types {
		symbols[typ.Name] = symbolDoc{node: typ.Decl, text: typ.Doc}
		values = append(values, typ.Consts...)
		values = append(values, typ.Vars...)
		functions = append(functions, typ.Funcs...)
		for _, method := range typ.Methods {
			symbols[typ.Name+"."+method.Name] = symbolDoc{node: method.Decl, text: method.Doc}
		}
	}
	for _, value := range values {
		// Value literals retain source expressions without go/doc's "filtered fields" placeholder.
		ast.Inspect(value.Decl, func(n ast.Node) bool {
			if lit, ok := n.(*ast.CompositeLit); ok {
				lit.Incomplete = false
			}
			if pair, ok := n.(*ast.KeyValueExpr); ok {
				if key, ok := shielded[pair.Key]; ok {
					pair.Key = key
				}
			}
			return true
		})
		// Only value literals need free comments; type and func comments sit in Doc/Comment fields.
		comments := innerComments(value.Decl, commentMap)
		for _, name := range value.Names {
			symbols[name] = symbolDoc{node: value.Decl, text: value.Doc, comments: comments}
		}
	}
	for _, function := range functions {
		symbols[function.Name] = symbolDoc{node: function.Decl, text: function.Doc}
	}
	required := slices.Sorted(maps.Keys(symbols))
	for _, typ := range pkg.Types {
		// Only the declared type's own members: a constraint or a nested type's are not members of typ.
		spec, ok := typ.Decl.Specs[0].(*ast.TypeSpec)
		if !ok {
			continue
		}
		var fields []*ast.Field
		isInterface := false
		switch node := spec.Type.(type) {
		case *ast.StructType:
			fields = node.Fields.List
		case *ast.InterfaceType:
			fields, isInterface = node.Methods.List, true
		}
		for _, field := range fields {
			list := &ast.FieldList{List: []*ast.Field{field}}
			// keep the member's trailing comment inside the wrapper, so the fragment cut keeps it
			if field.Comment != nil {
				list.Closing = field.Comment.End()
			}
			var member ast.Expr = &ast.StructType{Fields: list}
			if isInterface {
				member = &ast.InterfaceType{Methods: list}
			}
			for _, name := range field.Names {
				key := typ.Name + "." + name.Name
				if _, exists := symbols[key]; !exists && ast.IsExported(name.Name) {
					symbols[key] = symbolDoc{node: member, fragment: true}
				}
			}
		}
	}
	exampleNames := make(map[string]bool)
	for _, example := range examples {
		name := "Example" + example.Name
		play := program(example)
		if previous, exists := symbols[name]; exists {
			if !exampleNames[name] || previous.node != nil && play != nil {
				return packageDocs{}, fmt.Errorf("%w: %s", errAmbiguousSymbol, name)
			}
			if play == nil {
				continue // Keep a playable example over an unplayable one with the same name.
			}
		}
		exampleNames[name] = true
		// The example's doc comment names a test function the program does not contain, so it is not published.
		symbol := symbolDoc{example: true, output: example.Output, unordered: example.Unordered, emptyOutput: example.EmptyOutput}
		if play != nil {
			symbol.node = play
		}
		symbols[name] = symbol
	}
	return packageDocs{symbols: symbols, fset: fset, dir: dir, required: required}, nil
}

// shieldEntryKeys parenthesizes literal keys that name a constant or variable and returns wrapper to key.
// go/doc drops every element with an unexported key as a private field, but such a key belongs to a map or array.
// A private field that shares its name with a package-level value is published too; telling them apart needs type checking.
func shieldEntryKeys(files []*ast.File) map[ast.Expr]ast.Expr {
	values := map[string]bool{"true": true, "false": true}
	var decls []*ast.GenDecl
	for _, file := range files {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.VAR && gen.Tok != token.CONST {
				continue
			}
			decls = append(decls, gen)
			for _, spec := range gen.Specs {
				if spec, ok := spec.(*ast.ValueSpec); ok {
					for _, name := range spec.Names {
						values[name.Name] = true
					}
				}
			}
		}
	}
	shielded := map[ast.Expr]ast.Expr{}
	for _, decl := range decls {
		ast.Inspect(decl, func(n ast.Node) bool {
			if pair, ok := n.(*ast.KeyValueExpr); ok {
				if key, ok := pair.Key.(*ast.Ident); ok && values[key.Name] {
					pair.Key = &ast.ParenExpr{Lparen: key.Pos(), X: key, Rparen: key.End()}
					shielded[pair.Key] = key
				}
			}
			return true
		})
	}
	return shielded
}

// innerComments returns the comments go/doc's filtered declaration still reaches, minus its doc comment.
func innerComments(decl ast.Decl, commentMap ast.CommentMap) []*ast.CommentGroup {
	var groups []*ast.CommentGroup
	ast.Inspect(decl, func(n ast.Node) bool {
		for _, group := range commentMap[n] {
			if group.Pos() >= decl.Pos() && !slices.Contains(groups, group) {
				groups = append(groups, group)
			}
		}
		return true
	})
	slices.SortFunc(groups, func(a, b *ast.CommentGroup) int { return int(a.Pos() - b.Pos()) })
	return groups
}

// program returns the example as go/doc's standalone program, or nil when go/doc cannot build one.
func program(example *doc.Example) *ast.File {
	play := example.Play
	if play == nil {
		return nil
	}
	// go/doc renames a whole-file example to main but keeps its doc comment, which names a function the program lacks.
	if _, whole := example.Code.(*ast.File); whole {
		for index, decl := range play.Decls {
			fn, isFunc := decl.(*ast.FuncDecl)
			if !isFunc || fn.Recv != nil || fn.Name.Name != "main" || fn.Doc == nil {
				continue
			}
			play.Comments = slices.DeleteFunc(slices.Clone(play.Comments), func(group *ast.CommentGroup) bool { return group == fn.Doc })
			renamed := *fn
			renamed.Doc = nil
			play.Decls = slices.Clone(play.Decls)
			play.Decls[index] = &renamed
		}
	}
	play.Decls = slices.DeleteFunc(slices.Clone(play.Decls), func(decl ast.Decl) bool {
		gen, ok := decl.(*ast.GenDecl)
		return ok && gen.Tok == token.IMPORT && len(gen.Specs) == 0
	})
	return play
}

// compile builds a program as a package below dir, so it sees that module's requirements and internal packages.
// go/doc misses some declarations and imports an example needs, and only the compiler finds all of them.
func compile(dir string, source []byte) error {
	tmp, err := os.MkdirTemp("", "genapidocs-*")
	if err != nil {
		return fmt.Errorf("create temp directory: %w", err)
	}
	defer os.RemoveAll(tmp) //nolint:errcheck // Best-effort cleanup.
	file := filepath.Join(tmp, "main.go")
	const name = "genapidocs_example"
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": {filepath.Join(dir, name, "main.go"): file}})
	if err != nil {
		return fmt.Errorf("encode overlay: %w", err)
	}
	config := filepath.Join(tmp, "overlay.json")
	if err := errors.Join(os.WriteFile(file, source, 0o600), os.WriteFile(config, overlay, 0o600)); err != nil {
		return fmt.Errorf("write program: %w", err)
	}
	cmd := exec.Command("go", "build", "-buildvcs=false", "-overlay", config, "-o", os.DevNull, "./"+name) //nolint:gosec // Builds only, with a fixed package name.
	cmd.Dir = dir
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", errUnplayableExample, bytes.TrimSpace(output))
	}
	return nil
}

// codeIndented reports whether a line opens with CommonMark's four columns of indentation, counting tab stops.
func codeIndented(line string) bool {
	column := 0
	for _, r := range line {
		switch r {
		case ' ':
			column++
		case '\t':
			column += 4 - column%4
		default:
			return false
		}
		if column >= 4 {
			return true
		}
	}
	return false
}

// render replaces whole-line markers outside code fences and preserves the file's line endings.
// It returns nil for a page without markers. Blocks document the package in dir until a go:doc-package marker.
func (g generator) render(markdown []byte, dir string) ([]byte, error) {
	newline := "\n"
	if first := bytes.IndexByte(markdown, '\n'); first > 0 && markdown[first-1] == '\r' {
		newline = "\r\n"
	}
	var result bytes.Buffer
	var names []string
	var fence string
	blocks, opened := 0, 0
	marked := false
	checkAll := false
	packageDir := dir
	used := map[string]packageDocs{}
	selected := map[ast.Node]bool{}
	for index, line := range strings.SplitAfter(string(markdown), "\n") {
		content := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		// A block's old body is regenerated, so a damaged fence inside it must not hide the closing marker.
		if names == nil {
			match := fencePattern.FindStringSubmatch(content)
			if match != nil && fence == "" && match[1][0] == '`' && strings.Contains(match[2], "`") {
				match = nil // CommonMark: a backtick fence's info string cannot contain a backtick.
			}
			if match != nil {
				if fence == "" {
					fence = match[1]
				} else if match[1][0] == fence[0] && len(match[1]) >= len(fence) && strings.TrimSpace(match[2]) == "" {
					fence = ""
				}
			}
			if fence != "" || match != nil {
				fmt.Fprint(&result, line)
				continue
			}
			if codeIndented(content) {
				// An indented marker may sit in a list item, where CommonMark does not read it as code.
				if nearMarker.MatchString(strings.TrimSpace(content)) {
					return nil, fmt.Errorf("%w: indented marker at line %d", errMalformedBlocks, index+1)
				}
				fmt.Fprint(&result, line)
				continue
			}
		}
		content = strings.TrimSpace(content)
		if rest, opener := strings.CutPrefix(content, "<!-- go:doc "); opener && strings.HasSuffix(rest, " -->") {
			if names != nil {
				return nil, fmt.Errorf("%w at line %d", errMalformedBlocks, index+1)
			}
			names = strings.Fields(strings.TrimSuffix(rest, " -->"))
			if len(names) == 0 {
				return nil, fmt.Errorf("%w at line %d", errMalformedBlocks, index+1)
			}
			opened = index + 1
			fmt.Fprint(&result, line)
			continue
		}
		if content == "<!-- /go:doc -->" {
			if names == nil {
				return nil, fmt.Errorf("%w at line %d", errMalformedBlocks, index+1)
			}
			docs, err := g.load(packageDir)
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", opened, err)
			}
			used[docs.dir] = docs
			body, err := renderSymbols(names, docs, selected)
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", opened, err)
			}
			result.Write(bytes.ReplaceAll(body, []byte("\n"), []byte(newline)))
			fmt.Fprint(&result, newline, line)
			names = nil
			blocks++
			continue
		}
		if names != nil {
			continue
		}
		if match := packageMarker.FindStringSubmatch(content); match != nil {
			packageDir = filepath.Join(dir, filepath.FromSlash(match[1]))
			marked = true
		} else if content == "<!-- go:doc-all -->" {
			checkAll, marked = true, true
		} else if nearMarker.MatchString(content) {
			// A misspelled marker would otherwise read as prose and leave its block stale.
			return nil, fmt.Errorf("%w at line %d", errMalformedBlocks, index+1)
		}
		fmt.Fprint(&result, line)
	}
	if names != nil {
		return nil, fmt.Errorf("%w: missing closing marker for line %d", errMalformedBlocks, opened)
	}
	if fence != "" {
		// An open fence would silently hide every marker below it.
		return nil, fmt.Errorf("%w: unclosed code fence", errMalformedBlocks)
	}
	if blocks == 0 {
		if marked {
			return nil, errNoBlocks
		}
		return nil, nil
	}
	if checkAll {
		var missing []string
		for _, docs := range used {
			for _, name := range docs.required {
				if !selected[docs.symbols[name].node] {
					missing = append(missing, name)
				}
			}
		}
		slices.Sort(missing)
		if len(missing) > 0 {
			return nil, fmt.Errorf("%w: %s", errUndocumentedAPI, strings.Join(missing, ", "))
		}
	}
	return result.Bytes(), nil
}

// renderSymbols prints declarations once per block and rejects marker text in generated content.
func renderSymbols(names []string, docs packageDocs, selected map[ast.Node]bool) ([]byte, error) {
	var code bytes.Buffer
	seen := map[ast.Node]bool{}
	for _, name := range names {
		symbol, ok := docs.symbols[name]
		if !ok {
			return nil, fmt.Errorf("%w: %s", errUnknownSymbol, name)
		}
		if symbol.node == nil {
			return nil, fmt.Errorf("%w: %s uses declarations from outside the example", errUnplayableExample, name)
		}
		if seen[symbol.node] {
			continue
		}
		seen[symbol.node] = true
		selected[symbol.node] = true
		var formatted bytes.Buffer
		// Indent with spaces for markdownlint; the printer escapes literals, so their tabs survive.
		config := printer.Config{Mode: printer.UseSpaces, Tabwidth: 4}
		var node any = symbol.node
		if symbol.comments != nil {
			node = &printer.CommentedNode{Node: symbol.node, Comments: symbol.comments}
		}
		if err := config.Fprint(&formatted, docs.fset, node); err != nil {
			return nil, fmt.Errorf("format %s: %w", name, err)
		}
		printed := bytes.TrimRight(formatted.Bytes(), "\n")
		if symbol.fragment {
			// Drop the wrapper's braces and one indent level from every line, not only the first.
			printed = printed[bytes.IndexByte(printed, '{')+1 : bytes.LastIndexByte(printed, '}')]
			printed = bytes.TrimSpace(dedent(printed))
		}
		if symbol.example {
			if err := compile(docs.dir, printed); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
		}
		goFence := codeFence(append([]byte(symbol.text), printed...))
		fmt.Fprintln(&code)
		fmt.Fprint(&code, goFence, "go\n")
		if text := strings.TrimSpace(symbol.text); text != "" {
			for line := range strings.SplitSeq(text, "\n") {
				// Doc text is prose, so its tabs are only gofmt code-block indentation.
				fmt.Fprint(&code, strings.TrimRight("// "+strings.ReplaceAll(line, "\t", "    "), " ")+"\n")
			}
		}
		code.Write(printed)
		fmt.Fprint(&code, "\n", goFence, "\n")
		if symbol.output != "" || symbol.emptyOutput {
			label := "Output:"
			if symbol.unordered {
				label = "Unordered output:"
			}
			outFence := codeFence([]byte(symbol.output))
			fmt.Fprint(&code, "\n", label, "\n\n", outFence, "text\n", symbol.output, outFence, "\n")
		}
	}
	if bytes.Contains(code.Bytes(), []byte("<!-- go:doc")) || bytes.Contains(code.Bytes(), []byte("<!-- /go:doc")) {
		return nil, errGeneratedMarker
	}
	return code.Bytes(), nil
}

// dedent drops one indent level from each printed line, except lines inside a raw string, which print verbatim.
func dedent(src []byte) []byte {
	file := token.NewFileSet().AddFile("", -1, len(src))
	var scan scanner.Scanner
	scan.Init(file, src, nil, scanner.ScanComments)
	var raw [][2]int
	for {
		pos, tok, lit := scan.Scan()
		if tok == token.EOF {
			break
		}
		if tok == token.STRING && lit[0] == '`' {
			raw = append(raw, [2]int{file.Offset(pos), file.Offset(pos) + len(lit)})
		}
	}
	var out bytes.Buffer
	offset := 0
	for line := range bytes.Lines(src) {
		start := offset
		offset += len(line)
		if !slices.ContainsFunc(raw, func(r [2]int) bool { return r[0] < start && start < r[1] }) {
			line = bytes.TrimPrefix(line, []byte("    "))
		}
		out.Write(line)
	}
	return out.Bytes()
}

// codeFence returns a backtick fence longer than any backtick run in content, so content cannot close it.
func codeFence(content []byte) string {
	longest, run := 2, 0
	for _, c := range content {
		if c == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return strings.Repeat("`", longest+1)
}
