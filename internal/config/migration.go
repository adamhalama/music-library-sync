package config

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// MigrateV2 never initializes an engine or creates state directories. A nil
// confirmation callback is a preview, with no writes (including backups).
func MigrateV2(path string, titleID bool, out io.Writer, confirm func() (bool, error)) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("migration requires a regular config file: %s", path)
	}
	original, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	before, err := ParseSingleFile(path, original)
	if err != nil {
		return err
	}
	if before.Version != 1 {
		return fmt.Errorf("config migration requires version 1 (found version %d)", before.Version)
	}
	if err := Validate(before); err != nil {
		return err
	}
	after := before
	after.Version = 2
	bitrate := DefaultDeemixBitrate
	after.Defaults.Deemix.BitrateKbps = &bitrate
	if titleID {
		trackPattern := "{title} [{id}]"
		playlistPattern := "{playlist[title]}_{title} [{id}]"
		after.Defaults.SCDL = SCDLNames{NameFormat: &trackPattern, PlaylistNameFormat: &playlistPattern}
	}
	after.Sources = append([]Source(nil), before.Sources...)
	var preview strings.Builder
	fmt.Fprintf(&preview, "%s · version 1 -> 2 · defaults.deemix.bitrate_kbps = %d\n", path, bitrate)
	for i := range after.Sources {
		s := &after.Sources[i]
		from, to := s.Adapter.Kind, s.Adapter.Kind
		switch s.Adapter.Kind {
		case "deemix":
			previous, remaining, err := legacyBitrate(s.Adapter.ExtraArgs)
			if err != nil {
				return fmt.Errorf("source %q: %w", s.ID, err)
			}
			s.Adapter.ExtraArgs = remaining
			from = "deemix CLI default"
			if previous != 0 {
				from = fmt.Sprintf("deemix %d kbps", previous)
				if previous != bitrate {
					s.Adapter.BitrateKbps = &previous
				}
			}
			to = fmt.Sprintf("deemix %d kbps", s.Adapter.Bitrate(after.Defaults))
		case "scdl":
			if s.Sync.AppendOnly {
				from = "append-only, fixed title [ID]"
				to = from
			} else {
				if err := liftNameFlags(&s.Adapter); err != nil {
					return fmt.Errorf("source %q: %w", s.ID, err)
				}
				from = describeNames(s.Adapter.SCDLNames)
				to = describeNames(s.NameFormats(after.Defaults))
			}
		}
		fmt.Fprintf(&preview, "  %s: %s -> %s\n", s.ID, from, to)
	}
	if err := Validate(after); err != nil {
		return err
	}
	updated, err := editYAML(original, before, after, nil)
	if err != nil {
		return err
	}
	fmt.Fprintln(&preview, "Source IDs, URLs, targets, state, archives and sync policies stay unchanged.")
	if _, err := io.WriteString(out, preview.String()); err != nil {
		return err
	}
	if confirm == nil {
		return nil
	}
	ok, err := confirm()
	if err != nil || !ok {
		return err
	}
	return publishConfig(path, original, updated, out)
}

func describeNames(names SCDLNames) string {
	if names == (SCDLNames{}) {
		return "scdl.cfg names"
	}
	value := func(setting *string) string {
		if setting == nil {
			return "scdl.cfg"
		}
		return *setting
	}
	return fmt.Sprintf("track %s, playlist %s", value(names.NameFormat), value(names.PlaylistNameFormat))
}

func liftNameFlags(a *AdapterSpec) error {
	var kept []string
	for i := 0; i < len(a.ExtraArgs); i++ {
		flag, value, inline := strings.Cut(a.ExtraArgs[i], "=")
		var dest **string
		switch flag {
		case "--name-format":
			dest = &a.NameFormat
		case "--playlist-name-format":
			dest = &a.PlaylistNameFormat
		default:
			kept = append(kept, a.ExtraArgs[i])
			continue
		}
		if *dest != nil {
			return fmt.Errorf("duplicate %s", flag)
		}
		if !inline && i+1 < len(a.ExtraArgs) {
			i++
			value = a.ExtraArgs[i]
		}
		*dest = &value
	}
	a.ExtraArgs = kept
	return nil
}

func legacyBitrate(args []string) (int, []string, error) {
	var bitrate int
	var kept []string
	for i := 0; i < len(args); i++ {
		flag, value, inline := strings.Cut(args[i], "=")
		if flag != "--bitrate" && flag != "-b" {
			kept = append(kept, args[i])
			continue
		}
		if bitrate != 0 {
			return 0, nil, fmt.Errorf("multiple bitrate flags in extra_args")
		}
		if !inline && i+1 < len(args) {
			i++
			value = args[i]
		}
		n, err := strconv.Atoi(value)
		if err != nil || (n != 128 && n != 320) {
			return 0, nil, fmt.Errorf("expected 128 or 320 after %s", flag)
		}
		bitrate = n
	}
	return bitrate, kept, nil
}

// Serialize against both migration commands. Only config migration requests
// a permanent v1 backup and supplies a writer for its location.
func publishConfig(path string, original, updated []byte, out io.Writer) error {
	lock, err := os.OpenFile(path+".udl-migrate.lock", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(lock.Name())
	if err := lock.Close(); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".udl-config-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := writePrivate(tmp, updated); err != nil {
		return err
	}
	if original == nil {
		// Link publishes the completed file only if the destination is absent.
		if err := os.Link(tmp.Name(), path); err != nil {
			if os.IsExist(err) {
				return fmt.Errorf("config changed since preview; reopen %s", path)
			}
			return err
		}
		return nil
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("config changed since preview; expected a regular file at %s", path)
	}
	current, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, original) {
		return fmt.Errorf("config changed since preview; reopen %s", path)
	}
	if out == nil {
		return replaceTempFile(tmp.Name(), path)
	}
	backup, err := os.CreateTemp(dir, filepath.Base(path)+".v1.bak-*")
	if err != nil {
		return err
	}
	if err := writePrivate(backup, original); err != nil {
		os.Remove(backup.Name())
		return err
	}
	fmt.Fprintln(out, "Backup:", backup.Name())
	return os.Rename(tmp.Name(), path)
}

func writePrivate(file *os.File, payload []byte) error {
	_, err := file.Write(payload)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return err
}
