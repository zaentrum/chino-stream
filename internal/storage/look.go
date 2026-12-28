package storage

import (
	"context"
	"path/filepath"
	"strings"
)

// Look runs do, which reads the file at path itself, as one call of its root:
// with several roots within the limit (ErrAway), as every other call here.
// Who asks the same what of the same path meanwhile joins it, so do has to
// answer alike for every caller of them.
func Look(ctx context.Context, what, path string, do func() error) error {
	if direct(path) {
		return do()
	}
	_, err := ask(ctx, "look "+what, path, false, func(context.Context, *root, *call) (struct{}, error) {
		return struct{}{}, do()
	})
	return err
}

// Add names a further root found after SetRoots: a volume mounted beside the
// others, which the first file named on it shows. A folder that is a root's
// already, or lies in one, stays that root's.
func Add(path string) {
	registry.Lock()
	defer registry.Unlock()
	if len(registry.folders) == 0 {
		return
	}
	clean := filepath.Clean(path)
	for _, f := range registry.folders {
		if clean == f.path || strings.HasPrefix(clean, strings.TrimSuffix(f.path, "/")+"/") {
			return
		}
	}
	registry.folders = append(registry.folders, folder{clean, newRoot(clean, true)})
	further.Add(1)
}
