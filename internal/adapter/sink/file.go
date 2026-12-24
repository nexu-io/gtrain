package sink

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/nexu-io/gtrain/internal/model"
)

// File appends every committed root event, unchanged (derived events
// nested), one JSON line each, to Path.
type File struct {
	Path string
}

func (f *File) Emit(evs []model.Event) error {
	if len(evs) == 0 {
		return nil
	}
	var buf bytes.Buffer
	for _, ev := range evs {
		line, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	if err := os.MkdirAll(filepath.Dir(f.Path), 0o755); err != nil {
		return err
	}
	fh, err := os.OpenFile(f.Path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	// One write: O_APPEND keeps concurrent writers' lines whole.
	_, err = fh.Write(buf.Bytes())
	if cerr := fh.Close(); err == nil {
		err = cerr
	}
	return err
}
