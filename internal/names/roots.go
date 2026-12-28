package names

import "fmt"

// This file is chino-stream's own, beside the copy in names.go.

// Roots are the folders of the table, as Check reads them for nil: the places,
// and the folder of the further volumes of the default table.
func (t Table) Roots() []string { return t.roots() }

// FromEnv is the mount table MEDIA_VOLUMES names, read through lookup
// (os.LookupEnv), and the default table without it. A table that cannot be
// held, an empty value among them, is refused: nothing of it is trimmed.
func FromEnv(lookup func(string) (string, bool)) (Table, error) {
	value, set := lookup("MEDIA_VOLUMES")
	if !set {
		return DefaultTable(), nil
	}
	t, err := ParseTable(value)
	if err != nil {
		return Table{}, fmt.Errorf("MEDIA_VOLUMES=%q: %w", value, err)
	}
	return t, nil
}
