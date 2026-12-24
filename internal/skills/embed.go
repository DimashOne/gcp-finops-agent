package skills

import (
	"embed"
	"io/fs"
)

//go:embed */SKILL.md
var embeddedFS embed.FS

// FS returns an fs.FS rooted at the embedded skills directories, compatible with
// google.golang.org/adk/v2/tool/skilltoolset/skill.NewFileSystemSource.
func FS() fs.FS {
	return embeddedFS
}

func Names() []string {
	entries, err := fs.ReadDir(embeddedFS, ".")
	if err != nil {
		panic(err) // the embedded root always exists
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}
