package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/fileops"
)

// PhoneHistory is a one-way exclusion list. It never grants permission to
// download or import a track. The binding includes the provider and playlist.
type PhoneHistory struct {
	SourceID  string   `json:"sourceId"`
	Binding   string   `json:"binding"`
	IDs       []string `json:"ids"`
	Protected []string `json:"protected,omitempty"`
}

type PhoneFile struct {
	ID       string `json:"id"`
	Position int    `json:"position"`
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
}

type PhoneManifest struct {
	SourceID string      `json:"sourceId"`
	Binding  string      `json:"binding"`
	Files    []PhoneFile `json:"files"`
}

type phoneLedger struct {
	History  PhoneHistory         `json:"history"`
	Approved map[string]int       `json:"approved"`
	Pending  map[string]PhoneFile `json:"pending"`
	Files    []PhoneFile          `json:"files"`
}

func PhoneBinding(src config.Source) string {
	raw, _, _ := strings.Cut(src.URL, "?")
	return fmt.Sprintf("%x", sha256.Sum256([]byte(src.ID+"\x00"+src.Adapter.Kind+"\x00"+strings.TrimSuffix(raw, "/"))))
}

func phoneID(src config.Source, id string) bool {
	if src.Type == config.SourceTypeSpotify {
		return exactSpotifyID(id)
	}
	return validLikeID(id) && id[0] != '0'
}

var errPhone = errors.New("invalid or conflicting phone source records")

func decodePhone(data []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if len(data) > 16<<20 || d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		return errPhone
	}
	return nil
}

func (h PhoneHistory) validate(src config.Source) error {
	if h.SourceID != src.ID || h.Binding != PhoneBinding(src) || len(h.IDs) == 0 || !slices.IsSorted(h.IDs) {
		return errPhone
	}
	for i, id := range h.IDs {
		if !phoneID(src, id) || i > 0 && h.IDs[i-1] == id {
			return errPhone
		}
	}
	for _, name := range h.Protected {
		if name == "" || filepath.Base(name) != name || strings.ContainsAny(name, "\r\n\x00") {
			return errPhone
		}
	}
	return nil
}

func (f PhoneFile) valid(src config.Source) bool {
	return phoneID(src, f.ID) && f.Position > 0 && f.Size > 0 && f.Size <= 512<<20 && lowerSHA256(f.SHA256) && (validPublicationPath(f.Path) || src.Type == config.SourceTypeSoundCloud && safePublicationPath(f.Path) && strings.EqualFold(filepath.Ext(f.Path), ".m4a")) && !strings.ContainsAny(f.Path, "\r\n\x00")
}

// Check the actual file again before each trust boundary, including recovery.
func (f PhoneFile) Verify(root string) error {
	path := filepath.Join(root, f.Path)
	if real, err := filepath.EvalSymlinks(path); err != nil || real != path {
		return errPhone
	}
	stat, err := os.Lstat(path)
	if err != nil || !stat.Mode().IsRegular() || stat.Size() != f.Size {
		return errPhone
	}
	digest, err := hashVerifiedStageFile(path, f.Path)
	if err != nil || digest != f.SHA256 {
		return errPhone
	}
	return nil
}

func phoneLedgerPath(cfg config.Config) string {
	return filepath.Join(cfg.Defaults.StateDir, "phone.json")
}
func (l *phoneLedger) save(cfg config.Config, create bool) error {
	data, err := json.Marshal(l)
	if err != nil || len(data) > 16<<20 {
		return errPhone
	}
	if create {
		return fileops.CreateDurable(phoneLedgerPath(cfg), data)
	}
	return fileops.ReplaceDurable(phoneLedgerPath(cfg), data)
}

func loadPhoneLedger(cfg config.Config, src config.Source) (phoneLedger, error) {
	var l phoneLedger
	data, err := readPrivateFile(phoneLedgerPath(cfg))
	if err != nil || decodePhone(data, &l) != nil || l.History.validate(src) != nil || l.Approved == nil || l.Pending == nil || l.Files == nil {
		return l, errPhone
	}
	for id, n := range l.Approved {
		if !phoneID(src, id) || n <= 0 {
			return l, errPhone
		}
	}
	seen, paths := map[string]bool{}, map[string]bool{}
	check := func(f PhoneFile) bool {
		key := fileops.ComparisonKey(f.Path)
		if !f.valid(src) || l.Approved[f.ID] != f.Position || seen[f.ID] || paths[key] {
			return false
		}
		seen[f.ID], paths[key] = true, true
		return true
	}
	for _, f := range l.Files {
		if !check(f) {
			return l, errPhone
		}
	}
	for id, f := range l.Pending {
		if id != f.ID || !check(f) {
			return l, errPhone
		}
	}
	return l, nil
}

// UpdatePhoneHistory accepts additions only. A removed local file or an older
// sender cannot make an earlier recording eligible for another download.
func UpdatePhoneHistory(cfg config.Config, src config.Source, in io.Reader, init bool) error {
	data, err := io.ReadAll(io.LimitReader(in, 16<<20+1))
	var h PhoneHistory
	if err != nil || decodePhone(data, &h) != nil || h.validate(src) != nil {
		return errPhone
	}
	if init {
		l := phoneLedger{h, map[string]int{}, map[string]PhoneFile{}, []PhoneFile{}}
		return l.save(cfg, true)
	}
	l, err := loadPhoneLedger(cfg, src)
	if err != nil {
		return err
	}
	union := func(a, b []string) []string {
		all := append(slices.Clone(a), b...)
		slices.Sort(all)
		return slices.Compact(all)
	}
	ids, names := union(l.History.IDs, h.IDs), union(l.History.Protected, h.Protected)
	if slices.Equal(ids, l.History.IDs) && slices.Equal(names, l.History.Protected) {
		return nil
	}
	l.History.IDs, l.History.Protected = ids, names
	return l.save(cfg, false)
}

func publishedPhoneRoot(cfg config.Config, src config.Source) string {
	return filepath.Join(cfg.LibrarySync.Root, src.ID)
}

// Recovery only promotes a prepared, user-approved recording with an exact
// published file. Missing destinations remain retryable through publication.
func recoverPhone(cfg config.Config, src config.Source) (phoneLedger, error) {
	l, err := loadPhoneLedger(cfg, src)
	if err != nil {
		return l, err
	}
	changed := false
	root := publishedPhoneRoot(cfg, src)
	for id, f := range l.Pending {
		path := filepath.Join(root, f.Path)
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			continue
		}
		if f.Verify(root) != nil || fileops.SyncExisting(path) != nil {
			return l, errPhone
		}
		l.Files = append(l.Files, f)
		delete(l.Pending, id)
		changed = true
	}
	if changed {
		err = l.save(cfg, false)
	}
	return l, err
}

func (r *PublicationRequest) BindPhone(cfg config.Config, src config.Source) error {
	l, err := recoverPhone(cfg, src)
	if err != nil {
		return err
	}
	r.PhoneKnown = map[string]bool{}
	for _, id := range l.History.IDs {
		r.PhoneKnown[id] = true
	}
	for _, f := range l.Files {
		r.PhoneKnown[f.ID] = true
	}
	r.PhoneProtected = l.History.Protected
	r.PhoneApproved = map[string]bool{}
	for id := range l.Approved {
		r.PhoneApproved[id] = true
	}
	json.NewEncoder(r.digest).Encode([]any{l.History, l.Files})
	r.phoneApproval = func(selected map[string]int) error {
		for id, pos := range selected {
			if r.PhoneKnown[id] || !phoneID(src, id) || pos <= 0 {
				return errPhone
			}
			if f, ok := l.Pending[id]; ok {
				f.Position = pos
				l.Pending[id] = f
			}
			l.Approved[id] = pos
		}
		return l.save(cfg, false)
	}
	return nil
}

func phoneTrack(t VerifiedTrack) PhoneFile {
	return PhoneFile{t.ID, t.Position, t.Media.Path, t.Media.Size, t.Media.SHA256}
}

func PreparePhoneFile(cfg config.Config, src config.Source, t VerifiedTrack) error {
	l, err := loadPhoneLedger(cfg, src)
	if err != nil {
		return err
	}
	f := phoneTrack(t)
	if !f.valid(src) || l.Approved[f.ID] != f.Position || f.Verify(src.TargetDir) != nil {
		return errPhone
	}
	for _, old := range l.Files {
		if old.ID == f.ID || fileops.ComparisonKey(old.Path) == fileops.ComparisonKey(f.Path) {
			return errPhone
		}
	}
	for id, old := range l.Pending {
		if id == f.ID && old != f || id != f.ID && fileops.ComparisonKey(old.Path) == fileops.ComparisonKey(f.Path) {
			return errPhone
		}
	}
	l.Pending[f.ID] = f
	return l.save(cfg, false)
}

func RecordPhoneFile(cfg config.Config, src config.Source, t VerifiedTrack) error {
	l, err := loadPhoneLedger(cfg, src)
	if err != nil {
		return err
	}
	f := phoneTrack(t)
	if l.Pending[f.ID] != f || f.Verify(publishedPhoneRoot(cfg, src)) != nil {
		return errPhone
	}
	delete(l.Pending, f.ID)
	l.Files = append(l.Files, f)
	return l.save(cfg, false)
}

func PhoneHandoff(cfg config.Config, src config.Source, args []string, out io.Writer) error {
	l, err := recoverPhone(cfg, src)
	if err != nil {
		return err
	}
	if len(args) == 1 && args[0] == "manifest" {
		return json.NewEncoder(out).Encode(PhoneManifest{src.ID, PhoneBinding(src), l.Files})
	}
	if len(args) == 3 && args[0] == "file" {
		for _, f := range l.Files {
			if f.ID != args[1] || f.SHA256 != args[2] {
				continue
			}
			root := publishedPhoneRoot(cfg, src)
			if f.Verify(root) != nil {
				return errPhone
			}
			file, err := os.Open(filepath.Join(root, f.Path))
			if err != nil {
				return err
			}
			defer file.Close()
			n, err := io.CopyN(out, file, f.Size)
			if err != nil || n != f.Size {
				return errPhone
			}
			return nil
		}
	}
	return errPhone
}
