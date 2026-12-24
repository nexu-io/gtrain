package ledger

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/nexu-io/gtrain/internal/model"
)

// Receipts is the write-once evidence store.
//
//	receipts/<content>/<check-slug>.<receipt id>.json      one file per run
//	receipts/_inputs/<check-slug>/<key>/<receipt id>       reuse index
//
// Each run has a separate receipt
// so a re-run (after a failure, or under a new check definition) adds
// evidence instead of overwriting it. "Latest" is the greatest receipt id,
// which is time-ordered (UUIDv7). The reuse index key is
// sha256(def_hash "\n" input_key); its entries name the content directory.
type Receipts struct{ Dir string }

const inputsDir = "_inputs"

// ErrExists is returned when a receipt id is already stored.
var ErrExists = errors.New("receipt already exists")

// Slug maps a check name to a file-name-safe form. Different names may
// share a slug; lookups compare the stored name.
func Slug(check string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(check) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	if b.Len() == 0 {
		return "-"
	}
	return b.String()
}

func inputKey(defHash, input string) string {
	sum := sha256.Sum256([]byte(defHash + "\n" + input))
	return hex.EncodeToString(sum[:16])
}

func (r *Receipts) path(content, check, id string) string {
	return filepath.Join(r.Dir, content, Slug(check)+"."+id+".json")
}

// Put stores rc write-once. It assigns rc.ID when empty and requires the
// content hash, check name, kind, result and def_hash (check receipts).
func (r *Receipts) Put(rc *model.Receipt) error {
	if rc.ID == "" {
		rc.ID = model.NewID()
	}
	switch {
	case !model.IsHash(rc.Content):
		return fmt.Errorf("receipt %s: content %q is not a hash", rc.ID, rc.Content)
	case rc.Check == "":
		return fmt.Errorf("receipt %s: no check name", rc.ID)
	case !rc.Result.Valid():
		return fmt.Errorf("receipt %s: result %q", rc.ID, rc.Result)
	case rc.Kind == "":
		return fmt.Errorf("receipt %s: no kind", rc.ID)
	case rc.Kind == model.ReceiptCheck && rc.DefHash == "":
		return fmt.Errorf("receipt %s: check receipt without def_hash", rc.ID)
	case strings.ContainsAny(rc.ID, "./"):
		return fmt.Errorf("receipt id %q", rc.ID)
	}
	data, err := json.MarshalIndent(rc, "", "  ")
	if err != nil {
		return err
	}
	p := r.path(rc.Content, rc.Check, rc.ID)
	if err := writeOnce(p, append(data, '\n')); err != nil {
		return err
	}
	if rc.DefHash != "" && rc.InputKey != "" {
		idx := filepath.Join(r.Dir, inputsDir, Slug(rc.Check), inputKey(rc.DefHash, rc.InputKey), rc.ID)
		if err := writeOnce(idx, []byte(rc.Content+"\n")); err != nil {
			return fmt.Errorf("receipt %s stored but not indexed: %w", rc.ID, err)
		}
	}
	return nil
}

func writeOnce(p string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o444)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s: %w", p, ErrExists)
	}
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(p)
	}
	return err
}

func readReceipt(p string) (*model.Receipt, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var rc model.Receipt
	if err := json.Unmarshal(data, &rc); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	return &rc, nil
}

// Get reads one receipt; nil, nil when it does not exist.
func (r *Receipts) Get(content, check, id string) (*model.Receipt, error) {
	rc, err := readReceipt(r.path(content, check, id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || rc.Check != check {
		return nil, err
	}
	return rc, nil
}

// List returns every receipt bound to content, oldest first.
func (r *Receipts) List(content string) ([]model.Receipt, error) {
	if !model.IsHash(content) {
		return nil, nil
	}
	names, err := readNames(filepath.Join(r.Dir, content))
	if err != nil {
		return nil, err
	}
	var out []model.Receipt
	for _, n := range names {
		if !strings.HasSuffix(n, ".json") {
			continue
		}
		rc, err := readReceipt(filepath.Join(r.Dir, content, n))
		if err != nil {
			return nil, err
		}
		out = append(out, *rc)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Latest returns the newest receipt of check bound to content, or nil.
func (r *Receipts) Latest(content, check string) (*model.Receipt, error) {
	if !model.IsHash(content) {
		return nil, nil
	}
	names, err := readNames(filepath.Join(r.Dir, content))
	if err != nil {
		return nil, err
	}
	prefix := Slug(check) + "."
	for i := len(names) - 1; i >= 0; i-- {
		n := names[i]
		id := strings.TrimSuffix(strings.TrimPrefix(n, prefix), ".json")
		if !strings.HasPrefix(n, prefix) || !strings.HasSuffix(n, ".json") || strings.Contains(id, ".") {
			continue
		}
		rc, err := readReceipt(filepath.Join(r.Dir, content, n))
		if err != nil {
			return nil, err
		}
		if rc.Check == check {
			return rc, nil
		}
	}
	return nil, nil
}

// LatestByInput returns the newest receipt of check recorded with the same
// def_hash and input_key, whatever content it was bound to, or nil. This is
// the lookup for reuse across contents.
func (r *Receipts) LatestByInput(check, defHash, input string) (*model.Receipt, error) {
	if defHash == "" || input == "" {
		return nil, nil
	}
	dir := filepath.Join(r.Dir, inputsDir, Slug(check), inputKey(defHash, input))
	ids, err := readNames(dir)
	if err != nil {
		return nil, err
	}
	for i := len(ids) - 1; i >= 0; i-- {
		data, err := os.ReadFile(filepath.Join(dir, ids[i]))
		if errors.Is(err, os.ErrNotExist) {
			continue // an entry removed since the listing (a pruned draft store) is no receipt
		}
		if err != nil {
			return nil, err
		}
		rc, err := r.Get(strings.TrimSpace(string(data)), check, ids[i])
		if err != nil {
			return nil, err
		}
		if rc != nil && rc.DefHash == defHash && rc.InputKey == input {
			return rc, nil
		}
	}
	return nil, nil
}

// ListByInput returns every receipt of check recorded with the same
// def_hash and input_key, oldest first. Unlike LatestByInput, it finds
// earlier passes even after a later failure was indexed under the same key.
func (r *Receipts) ListByInput(check, defHash, input string) ([]model.Receipt, error) {
	if defHash == "" || input == "" {
		return nil, nil
	}
	dir := filepath.Join(r.Dir, inputsDir, Slug(check), inputKey(defHash, input))
	ids, err := readNames(dir)
	if err != nil {
		return nil, err
	}
	var out []model.Receipt
	for _, id := range ids {
		data, err := os.ReadFile(filepath.Join(dir, id))
		if err != nil {
			return nil, err
		}
		rc, err := r.Get(strings.TrimSpace(string(data)), check, id)
		if err != nil {
			return nil, err
		}
		if rc != nil && rc.DefHash == defHash && rc.InputKey == input {
			out = append(out, *rc)
		}
	}
	return out, nil
}

// Source returns the receipt of the run behind rc: rc itself, or the one a
// pass carried forward to new content names (it has the same check,
// def_hash and input_key). nil when that receipt is gone.
func (r *Receipts) Source(rc *model.Receipt) (*model.Receipt, error) {
	if rc.ReusedFrom == "" {
		return rc, nil
	}
	if rc.DefHash == "" || rc.InputKey == "" || strings.ContainsAny(rc.ReusedFrom, "./") {
		return nil, nil
	}
	data, err := os.ReadFile(filepath.Join(r.Dir, inputsDir, Slug(rc.Check), inputKey(rc.DefHash, rc.InputKey), rc.ReusedFrom))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return r.Get(strings.TrimSpace(string(data)), rc.Check, rc.ReusedFrom)
}

// readNames lists dir sorted by name; a missing dir is empty.
func readNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	return names, nil // os.ReadDir sorts by name
}
