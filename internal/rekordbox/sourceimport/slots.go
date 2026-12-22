package sourceimport

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/fileops"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const slotLedgerVersion = 1

// Slot states. A skipped slot stays reserved: nothing else may use it.
const (
	SlotReserved = "reserved"
	SlotSkipped  = "skipped"
	SlotImported = "imported"
)

// CollectionRow identifies one stored track and its exact Date Added.
type CollectionRow struct {
	ContentID string `json:"content_id"`
	UUID      string `json:"uuid,omitempty"`
	Path      string `json:"path"`
	CreatedAt string `json:"created_at"`
	StockDate string `json:"stock_date"`
}

// Slot is one approved Like. Refusal records why no Date Added was reserved.
type Slot struct {
	SoundCloudID string `json:"soundcloud_id"`
	Position     int    `json:"position"`
	CreatedAt    string `json:"created_at,omitempty"`
	StockDate    string `json:"stock_date,omitempty"`
	Refusal      string `json:"refusal,omitempty"`
	State        string `json:"state,omitempty"`
	// File and RowUUID are saved together before the first collection write and
	// never change afterwards. Only a row with this random UUID was added by
	// this slot; a matching path and date prove nothing.
	File      *engine.VerifiedMedia `json:"file,omitempty"`
	RowUUID   string                `json:"row_uuid,omitempty"`
	ContentID string                `json:"content_id,omitempty"`
}

var rowUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// Bind fixes the slot's file and row identity. A retry keeps both.
func (s *Slot) Bind(file engine.VerifiedMedia) error {
	if s.File != nil {
		if *s.File != file {
			return errReceiptChanged
		}
		return nil
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return err
	}
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	s.File, s.RowUUID = &file, fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
	return nil
}

var errReceiptChanged = errors.New("the worker's verified record differs from the file first bound to this slot")

// SlotBatch is one frozen selection: either a worker approval or a recent
// batch. Anchor is the newest source row at the time of reservation; every slot
// follows it.
type SlotBatch struct {
	Approval *engine.LikesApproval `json:"approval,omitempty"`
	Recent   *engine.RecentBatch   `json:"recent,omitempty"`
	Anchor   *CollectionRow        `json:"anchor,omitempty"`
	Slots    []Slot                `json:"slots"`
}

// tracks returns the selected Likes, oldest first.
func (b SlotBatch) tracks() []engine.ApprovedLike {
	if b.Recent == nil {
		return b.Approval.Tracks
	}
	tracks := slices.Clone(b.Recent.Selected)
	slices.Reverse(tracks)
	return tracks
}

// feed returns the newest-first order known when the batch was frozen. For a
// recent batch it is only part of the listing.
func (b SlotBatch) feed() []string {
	if b.Recent == nil {
		return b.Approval.Feed
	}
	return b.Recent.Order()
}

// SlotLedger holds every reservation of one Likes source in one Rekordbox
// library. The checksum detects damage, not deliberate forgery.
type SlotLedger struct {
	Version   int         `json:"version"`
	SourceID  string      `json:"source_id"`
	URL       string      `json:"url"`
	Library   string      `json:"worker_library"`
	TargetDir string      `json:"target_dir"`
	DBDir     string      `json:"rekordbox_db_dir"`
	LibraryID string      `json:"rekordbox_library_id"`
	Batches   []SlotBatch `json:"batches"`
	Checksum  string      `json:"checksum"`
}

// SlotLedgerPath names the ledger beside the source state. dbDir must be
// canonical, so a copy of a library never shares reservations with the original.
func SlotLedgerPath(statePath, dbDir string) string {
	return fmt.Sprintf("%s.slots-%x.json", statePath, sha256.Sum256([]byte(dbDir)))
}

// Digest identifies one of the ledger's batches.
func (l *SlotLedger) Digest(b SlotBatch) string {
	if b.Recent == nil {
		return b.Approval.Digest
	}
	return b.Recent.Digest(l.URL, l.Library)
}

func (l SlotLedger) validBatch(b SlotBatch) bool {
	if b.Recent != nil {
		return b.Approval == nil && b.Recent.Validate() == nil
	}
	return b.Approval != nil && b.Approval.Validate() == nil && b.Approval.URL == l.URL && b.Approval.Library == l.Library
}

func (l SlotLedger) Sum() string {
	l.Checksum = ""
	data, _ := json.Marshal(l) // Plain fields always marshal.
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// ReadSlotLedger returns nil when no reservation exists.
func ReadSlotLedger(path, dbDir string) (*SlotLedger, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	invalid := fmt.Errorf("Date Added reservations are damaged or belong to another library: %s", path)
	if !info.Mode().IsRegular() {
		return nil, invalid
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var l SlotLedger
	if json.Unmarshal(data, &l) != nil || l.DBDir != dbDir || !l.valid() {
		return nil, invalid
	}
	if canonical, err := json.Marshal(l); err != nil || !bytes.Equal(canonical, data) {
		return nil, invalid
	}
	return &l, nil
}

func (l *SlotLedger) Save(path string) error {
	l.Checksum = l.Sum()
	if !l.valid() {
		return errors.New("internal error: invalid Date Added reservations")
	}
	data, err := json.Marshal(l)
	if err != nil {
		return err
	}
	return fileops.ReplaceDurable(path, data)
}

func (l SlotLedger) valid() bool {
	if l.Version != slotLedgerVersion || l.SourceID != engine.LikesSourceID || l.LibraryID == "" || l.TargetDir == "" || l.DBDir == "" || l.Checksum != l.Sum() {
		return false
	}
	var last time.Time
	owned := map[string]bool{}
	uuids := map[string]bool{}
	digests := map[string]bool{}
	for _, batch := range l.Batches {
		if !l.validBatch(batch) {
			return false
		}
		digest, tracks := l.Digest(batch), batch.tracks()
		if digests[digest] || len(batch.Slots) != len(tracks) {
			return false
		}
		digests[digest] = true
		if batch.Anchor != nil {
			anchor, err := ParseTimestamp(batch.Anchor.CreatedAt)
			if err != nil {
				return false
			}
			if anchor.After(last) {
				last = anchor
			}
		}
		for i, slot := range batch.Slots {
			if slot.SoundCloudID != tracks[i].SoundCloudID || slot.Position != tracks[i].Position {
				return false
			}
			if slot.Refusal != "" {
				if slot.CreatedAt != "" || slot.State != "" || slot.File != nil || slot.RowUUID != "" {
					return false
				}
				continue
			}
			created, err := ParseTimestamp(slot.CreatedAt)
			if err != nil || !created.After(last) || FormatTimestamp(created) != slot.CreatedAt || owned[slot.SoundCloudID] {
				return false
			}
			if _, err := time.Parse(StockDateLayout, slot.StockDate); err != nil {
				return false
			}
			if slot.File == nil && slot.RowUUID != "" || slot.File != nil && (!rowUUID.MatchString(slot.RowUUID) || uuids[slot.RowUUID]) {
				return false
			}
			uuids[slot.RowUUID] = true
			imported := slot.State == SlotImported && slot.File != nil && slot.ContentID != ""
			pending := (slot.State == SlotReserved || slot.State == SlotSkipped) && slot.ContentID == ""
			if !imported && !pending {
				return false
			}
			last = created
			owned[slot.SoundCloudID] = true
		}
	}
	return true
}

// Newest returns the latest reserved Date Added. Later imports must follow it.
func (l *SlotLedger) Newest() time.Time {
	var newest time.Time
	if l == nil {
		return newest
	}
	for _, batch := range l.Batches {
		for _, slot := range batch.Slots {
			if created, err := ParseTimestamp(slot.CreatedAt); err == nil && created.After(newest) {
				newest = created
			}
		}
	}
	return newest
}

// Held returns the IDs whose slots are still waiting, including skipped ones.
func (l *SlotLedger) Held() map[string]bool {
	held := map[string]bool{}
	if l == nil {
		return held
	}
	for _, batch := range l.Batches {
		for _, slot := range batch.Slots {
			if slot.Refusal == "" && slot.State != SlotImported {
				held[slot.SoundCloudID] = true
			}
		}
	}
	return held
}

// Find returns the slot owned by an ID, or nil.
func (l *SlotLedger) Find(id string) *Slot {
	_, slot := l.owner(id)
	return slot
}

// Owner returns the digest of the batch whose slot belongs to an ID, or "".
func (l *SlotLedger) Owner(id string) string {
	batch, _ := l.owner(id)
	if batch == nil {
		return ""
	}
	return l.Digest(*batch)
}

func (l *SlotLedger) owner(id string) (*SlotBatch, *Slot) {
	if l == nil {
		return nil, nil
	}
	for i := range l.Batches {
		for j := range l.Batches[i].Slots {
			if slot := &l.Batches[i].Slots[j]; slot.SoundCloudID == id && slot.Refusal == "" {
				return &l.Batches[i], slot
			}
		}
	}
	return nil, nil
}

// Collection is a fresh reading of the Rekordbox library.
type Collection struct {
	LibraryID string
	Rows      []CollectionRow // tracks inside the source folder, by any alias
	Taken     []string        // every Date Added in the library
	UUIDs     []string        // every track UUID in the library
}

// aliasKey also joins names that differ only in case. The usual Mac volume
// treats them as one file, and the worker never publishes two such names.
func aliasKey(path string) string { return norm.NFC.String(cases.Fold().String(pathKey(path))) }

// Reserve appends a frozen approval. It never dates a Like older than one that
// already has a Date Added, even if unused time remains between two rows.
func (l *SlotLedger) Reserve(a engine.LikesApproval, c Collection, likes engine.VerifiedLikes, now time.Time, loc *time.Location) error {
	if a.URL != l.URL || a.Library != l.Library {
		return errors.New("Likes approval belongs to another source or worker library")
	}
	return l.reserve(SlotBatch{Approval: &a}, c, likes, now, loc)
}

// ReserveRecent appends the batches of a recent manifest that are not reserved
// yet, in the order they were prepared. The same rules apply as for an approval,
// based on the part of the listing each batch observed.
func (l *SlotLedger) ReserveRecent(m engine.RecentManifest, c Collection, now time.Time, loc *time.Location) error {
	if m.URL != l.URL || m.Library != l.Library {
		return errors.New("recent manifest belongs to another source or worker library")
	}
	reserved := map[string]int{}
	for i, batch := range l.Batches {
		reserved[l.Digest(batch)] = i + 1
	}
	// A batch dated after a later one would put its Likes in the wrong order.
	last, added := 0, false
	seen := map[string]bool{}
	for _, batch := range m.Batches {
		digest := batch.Digest(l.URL, l.Library)
		if seen[digest] {
			continue
		}
		seen[digest] = true
		at := reserved[digest]
		if at != 0 && (added || at < last) {
			return errors.New("recent manifest lists its batches in another order than they were reserved")
		}
		if at != 0 {
			last = at
			continue
		}
		added = true
		if err := l.reserve(SlotBatch{Recent: &batch}, c, m.Likes(), now, loc); err != nil {
			return err
		}
	}
	return nil
}

func (l *SlotLedger) reserve(batch SlotBatch, c Collection, likes engine.VerifiedLikes, now time.Time, loc *time.Location) error {
	digest := l.Digest(batch)
	if slices.ContainsFunc(l.Batches, func(b SlotBatch) bool { return l.Digest(b) == digest }) {
		return nil
	}
	last := now
	if newest := l.Newest(); newest.After(last) {
		last = newest
	}
	var anchored time.Time
	inCollection := map[string]bool{}
	for _, row := range c.Rows {
		inCollection[aliasKey(row.Path)] = true
		created, err := ParseTimestamp(row.CreatedAt)
		if err != nil {
			return err
		}
		if created.After(anchored) {
			anchored = created
			anchor := row
			batch.Anchor = &anchor
		}
	}
	if anchored.After(last) {
		last = anchored
	}
	dated := map[string]bool{}
	for id, file := range likes.Files {
		if inCollection[aliasKey(filepath.Join(l.TargetDir, file.Path))] {
			dated[id] = true
		}
	}
	feeds := [][]string{batch.feed(), likes.Order}
	for _, b := range l.Batches {
		feeds = append(feeds, b.feed())
		for _, slot := range b.Slots {
			if slot.Refusal == "" {
				dated[slot.SoundCloudID] = true
			}
		}
	}
	// Everything after the newest dated Like in a newest-first feed is older.
	older := map[string]bool{}
	for _, feed := range feeds {
		if i := slices.IndexFunc(feed, func(id string) bool { return dated[id] }); i >= 0 {
			for _, id := range feed[i+1:] {
				older[id] = true
			}
		}
	}
	taken := map[string]bool{}
	for _, created := range c.Taken {
		taken[created] = true
	}
	if loc == nil {
		loc = time.Local
	}
	for _, track := range batch.tracks() {
		slot := Slot{SoundCloudID: track.SoundCloudID, Position: track.Position}
		switch id := track.SoundCloudID; {
		case l.Find(id) != nil:
			slot.Refusal = "already reserved by an earlier approval"
		case dated[id]:
			slot.Refusal = "already in the collection, left unchanged"
		case older[id]:
			slot.Refusal = "older than a Like that already has a Date Added, and no slot was reserved for it"
		default:
			last = normalizeTimestamp(last.Add(time.Second))
			for taken[FormatTimestamp(last)] {
				last = normalizeTimestamp(last.Add(time.Second))
			}
			if ambiguousLocalTime(last, loc) {
				return errors.New("local time is ambiguous during a clock change; reserve Date Added after it passes")
			}
			slot.CreatedAt = FormatTimestamp(last)
			slot.StockDate = last.In(loc).Format(StockDateLayout)
			slot.State = SlotReserved
		}
		batch.Slots = append(batch.Slots, slot)
	}
	l.Batches = append(l.Batches, batch)
	return nil
}

// pyrekordbox reads stored times back as local wall-clock values, which cannot
// tell the two passes of a repeated hour apart.
func ambiguousLocalTime(t time.Time, loc *time.Location) bool {
	const wall = "2006-01-02T15:04:05"
	local := t.In(loc).Format(wall)
	return t.Add(-time.Hour).In(loc).Format(wall) == local || t.Add(time.Hour).In(loc).Format(wall) == local
}

// Slot outcomes for one run.
const (
	OutcomeImport      = "import"       // write the verified file at its slot
	OutcomeRecover     = "recover"      // an interrupted run already wrote it
	OutcomeImported    = "imported"     // nothing to do
	OutcomeWaiting     = "waiting"      // no verified file has arrived
	OutcomeSkipped     = "skipped"      // slot kept, import paused
	OutcomeRefused     = "refused"      // the slot can no longer be used safely
	OutcomeNotReserved = "not_reserved" // no slot was available at reservation
)

type SlotResult struct {
	SoundCloudID string `json:"soundcloud_id"`
	Position     int    `json:"position"`
	Approval     string `json:"approval"`
	Outcome      string `json:"outcome"`
	Reason       string `json:"reason,omitempty"`
	CollectionRow
	File *engine.VerifiedMedia `json:"file,omitempty"`
	Tags *Tags                 `json:"tags,omitempty"`
}

// SlotWindow is the Date Added range one batch owns. After is exclusive and
// empty when nothing precedes the batch; Through is inclusive.
type SlotWindow struct{ After, Through string }

// SlotPlan is the outcome of checking every slot against the collection.
type SlotPlan struct {
	Results []SlotResult
	// Expected and Windows let the writer repeat the placement checks.
	Expected []CollectionRow
	Windows  []SlotWindow
}

// Evaluate checks each slot's surroundings and file. A problem affects its own
// Like; a changed anchor or sibling stops the pending part of that batch only.
//
// Only batches selected by inScope can import or report anything, because likes
// describes files from their source alone. The others still keep their dates.
func (l *SlotLedger) Evaluate(ctx context.Context, c Collection, likes engine.VerifiedLikes, tags TagReader, inScope func(SlotBatch) bool) (SlotPlan, error) {
	var plan SlotPlan
	byID, byUUID := map[string]CollectionRow{}, map[string]CollectionRow{}
	ids, aliases, dates, uuids := map[string]int{}, map[string]int{}, map[string]int{}, map[string]int{}
	for _, row := range c.Rows {
		byID[row.ContentID] = row
		byUUID[row.UUID] = row
		ids[row.ContentID]++
		aliases[aliasKey(row.Path)]++
	}
	for _, created := range c.Taken {
		dates[created]++
	}
	for _, id := range c.UUIDs {
		uuids[id]++
	}
	// Rows with a slot's own UUID that sit exactly where the slot put them.
	owned := map[string]string{} // SoundCloud ID to content ID
	ours := map[string]bool{}
	for _, batch := range l.Batches {
		for _, slot := range batch.Slots {
			if slot.File == nil {
				continue
			}
			row, ok := byUUID[slot.RowUUID]
			if !ok || uuids[slot.RowUUID] != 1 || ids[row.ContentID] != 1 || slot.State == SlotImported && row.ContentID != slot.ContentID {
				continue
			}
			if SamePath(row.Path, filepath.Join(l.TargetDir, slot.File.Path)) && row.CreatedAt == slot.CreatedAt && row.StockDate == slot.StockDate {
				owned[slot.SoundCloudID] = row.ContentID
				ours[row.ContentID] = true
			}
		}
	}
	for id := range ours {
		plan.Expected = append(plan.Expected, byID[id])
	}
	reservedEnd := ""
	for _, batch := range l.Batches {
		// The anchor can precede slots an earlier batch still holds. Those dates
		// belong to that batch alone.
		window, stale := SlotWindow{After: reservedEnd}, ""
		if batch.Anchor != nil {
			window.After = max(window.After, batch.Anchor.CreatedAt)
			if byID[batch.Anchor.ContentID] != *batch.Anchor || ids[batch.Anchor.ContentID] != 1 {
				stale = "the track before this batch changed or left the collection"
			}
		}
		for _, slot := range batch.Slots {
			if slot.Refusal != "" {
				continue
			}
			window.Through = slot.CreatedAt
			reservedEnd = slot.CreatedAt
			if owned[slot.SoundCloudID] == "" && (slot.State == SlotImported || slot.File != nil && uuids[slot.RowUUID] > 0) {
				stale = "an imported track of this batch changed or left the collection"
			}
		}
		for _, row := range c.Rows {
			if !ours[row.ContentID] && row.CreatedAt > window.After && row.CreatedAt <= window.Through {
				stale = "another track occupies this batch's Date Added range"
			}
		}
		if !inScope(batch) {
			continue
		}
		imports := false
		for _, slot := range batch.Slots {
			result := SlotResult{SoundCloudID: slot.SoundCloudID, Position: slot.Position, Approval: l.Digest(batch),
				CollectionRow: CollectionRow{ContentID: slot.ContentID, CreatedAt: slot.CreatedAt, StockDate: slot.StockDate}}
			refuse := func(reason string) { result.Outcome, result.Reason = OutcomeRefused, reason }
			file, arrived := likes.Files[slot.SoundCloudID]
			switch {
			case slot.Refusal != "":
				result.Outcome, result.Reason = OutcomeNotReserved, slot.Refusal
			case owned[slot.SoundCloudID] != "":
				result.Outcome = OutcomeImported
				result.CollectionRow = byID[owned[slot.SoundCloudID]]
				result.File = slot.File
				if slot.State == SlotImported {
					break
				}
				result.Outcome = OutcomeRecover
				if !arrived || file != *slot.File {
					refuse(errReceiptChanged.Error())
				} else if aliases[aliasKey(result.Path)] != 1 {
					refuse("another track in the collection has the same file name")
				} else if dates[slot.CreatedAt] != 1 {
					refuse("another track already has this exact Date Added")
				} else if _, err := file.VerifyIn(l.TargetDir); err != nil {
					refuse(err.Error())
				}
			case slot.State == SlotImported:
				refuse("the imported track changed or left the collection")
			case slot.File != nil && uuids[slot.RowUUID] > 0:
				refuse("the track added by an interrupted import changed or is not unique")
			case slot.State == SlotSkipped:
				result.Outcome = OutcomeSkipped
			case stale != "":
				refuse(stale)
			case !arrived:
				result.Outcome = OutcomeWaiting
			case slot.File != nil && *slot.File != file:
				refuse(errReceiptChanged.Error())
			case !sameOrder(slot.SoundCloudID, batch, likes.Order):
				refuse("the current Likes order differs from the approval")
			case aliases[aliasKey(filepath.Join(l.TargetDir, file.Path))] > 0:
				refuse("its file is already in the collection with another Date Added")
			case dates[slot.CreatedAt] > 0:
				refuse("another track already has this exact Date Added")
			default:
				path, err := file.VerifyIn(l.TargetDir)
				if errors.Is(err, os.ErrNotExist) {
					result.Outcome = OutcomeWaiting
					break
				}
				if err == nil {
					var read Tags
					if read, err = tags.ReadTags(ctx, path); err == nil {
						stripSoundCloudFilenameID(&read, "soundcloud", slot.SoundCloudID)
						result.Tags = &read
					}
				}
				if err := ctx.Err(); err != nil {
					return plan, err
				}
				if err != nil {
					refuse(err.Error())
					break
				}
				result.Outcome, result.Path, result.File = OutcomeImport, path, &file
				imports = true
			}
			plan.Results = append(plan.Results, result)
		}
		if imports {
			plan.Windows = append(plan.Windows, window)
			if a := batch.Anchor; a != nil && !ours[a.ContentID] {
				ours[a.ContentID] = true
				plan.Expected = append(plan.Expected, *a)
			}
		}
	}
	slices.SortFunc(plan.Expected, func(a, b CollectionRow) int { return strings.Compare(a.ContentID, b.ContentID) })
	return plan, nil
}

// sameOrder reports whether an arrived Like still has the approved relation to
// every sibling the worker has ordered.
func sameOrder(id string, batch SlotBatch, order []string) bool {
	at := slices.Index(order, id)
	if at < 0 {
		// A recent window can end before this Like, which proves nothing.
		return batch.Recent != nil
	}
	position := map[string]int{}
	for _, slot := range batch.Slots {
		position[slot.SoundCloudID] = slot.Position
	}
	for i, other := range order {
		if p := position[other]; p != 0 && (i < at) != (p < position[id]) && i != at {
			return false
		}
	}
	return true
}
