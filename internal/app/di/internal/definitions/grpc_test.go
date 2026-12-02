package definitions

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fileManagerHandlers are the constructors of what serves the file manager of
// the panel: its requests, its transfers and its archives.
var fileManagerHandlers = []string{"NewGRPCFileHandler", "NewGRPCTransferHandler", "NewGRPCArchiveHandler"}

// Every handler of the file manager the daemon builds is confined by
// FileManagerBoundaries, see TestContainer_FileManagerRefusesAServerDirLinkedToADirectoryOfTheNode
// for what they make of a request, and only the container of the daemon builds
// them: a handler built with other boundaries, or none, would take the requests
// of the tenants of the game servers for requests of the node.
func TestFileManagerHandlersAreBuiltWithFileManagerBoundaries(t *testing.T) {
	moduleRoot, err := filepath.Abs(filepath.Join("..", "..", "..", "..", ".."))
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(moduleRoot, "go.mod"))

	here, err := filepath.Abs(".")
	require.NoError(t, err)

	built := map[string]int{}
	files := token.NewFileSet()

	err = filepath.WalkDir(moduleRoot, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if entry.IsDir() {
			if name != moduleRoot && (strings.HasPrefix(entry.Name(), ".") || entry.Name() == "testdata" || entry.Name() == "var") {
				return filepath.SkipDir
			}

			return nil
		}

		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}

		file, err := parser.ParseFile(files, name, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}

		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || !slices.Contains(fileManagerHandlers, calledName(call)) {
				return true
			}

			at := files.Position(call.Pos())
			handler := calledName(call)

			if filepath.Dir(name) != here {
				t.Errorf("%s: %s is built out of the container of the daemon", at, handler)

				return true
			}

			built[handler]++

			boundaries, ok := call.Args[len(call.Args)-1].(*ast.CallExpr)
			if !ok || call.Ellipsis == token.NoPos || calledName(boundaries) != "FileManagerBoundaries" {
				t.Errorf("%s: %s is not given FileManagerBoundaries(ctx, c)...", at, handler)
			}

			return true
		})

		return nil
	})
	require.NoError(t, err)

	for _, handler := range fileManagerHandlers {
		assert.Positive(t, built[handler], "the container of the daemon builds %s", handler)
	}
}

func calledName(call *ast.CallExpr) string {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return fun.Name
	case *ast.SelectorExpr:
		return fun.Sel.Name
	default:
		return ""
	}
}
