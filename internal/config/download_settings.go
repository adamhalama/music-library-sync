package config

import (
	"fmt"
	"regexp"
	"strings"
)

const DefaultDeemixBitrate = 320

type DeemixSettings struct {
	BitrateKbps *int `yaml:"bitrate_kbps,omitempty"`
}

type SCDLNames struct {
	NameFormat         *string `yaml:"name_format,omitempty"`
	PlaylistNameFormat *string `yaml:"playlist_name_format,omitempty"`
}

func (a AdapterSpec) Bitrate(defaults Defaults) int {
	if a.BitrateKbps != nil {
		return *a.BitrateKbps
	}
	if defaults.Deemix.BitrateKbps != nil {
		return *defaults.Deemix.BitrateKbps
	}
	return 0 // v1 leaves the flag to extra_args
}

func (s Source) NameFormats(defaults Defaults) SCDLNames {
	if s.Sync.AppendOnly || s.Adapter.Kind != "scdl" {
		return SCDLNames{}
	}
	names := defaults.SCDL
	if s.Adapter.NameFormat != nil {
		names.NameFormat = s.Adapter.NameFormat
	}
	if s.Adapter.PlaylistNameFormat != nil {
		names.PlaylistNameFormat = s.Adapter.PlaylistNameFormat
	}
	return names
}

// scdl expands these placeholders itself and supplies the file extension.
// Restrict patterns to basenames, without raw yt-dlp substitutions.
var namePattern = regexp.MustCompile(`^(?:[\pL\pN ._()\[\]-]|\{(?:title|id|user\[username\]|playlist\[(?:title|id|tracknumber)\])\})+$`)

func validateDownloadSettings(version int, names SCDLNames, quality DeemixSettings, source *Source) error {
	hasNames := names != (SCDLNames{})
	if version != 2 {
		if hasNames || quality.BitrateKbps != nil {
			return fmt.Errorf("name formats and bitrate_kbps require version 2")
		}
		return nil
	}
	if b := quality.BitrateKbps; b != nil && *b != 128 && *b != 320 {
		return fmt.Errorf("deemix bitrate_kbps must be 128 or 320")
	}
	for key, value := range map[string]*string{"name_format": names.NameFormat, "playlist_name_format": names.PlaylistNameFormat} {
		if value == nil {
			continue
		}
		if !namePattern.MatchString(*value) || strings.HasPrefix(*value, "-") || strings.TrimSpace(*value) != *value || (!strings.Contains(*value, "{title}") && !strings.Contains(*value, "{id}")) {
			return fmt.Errorf("%s must be a scdl basename pattern containing {title} or {id}", key)
		}
	}
	if source == nil {
		return nil
	}
	kind := source.Adapter.Kind
	if hasNames && (kind != "scdl" || source.Sync.AppendOnly) {
		return fmt.Errorf("name formats require a non-append-only scdl source")
	}
	if quality.BitrateKbps != nil && kind != "deemix" {
		return fmt.Errorf("bitrate_kbps requires deemix")
	}
	for _, arg := range source.Adapter.ExtraArgs {
		flag, _, _ := strings.Cut(strings.TrimSpace(arg), "=")
		if kind == "deemix" && (flag == "--bitrate" || strings.HasPrefix(flag, "-b")) {
			return fmt.Errorf("use bitrate_kbps instead of a bitrate flag in extra_args")
		}
		if kind == "scdl" && len(flag) > 2 {
			for _, managed := range []string{"--name-format", "--playlist-name-format", "--original-name", "--addtimestamp", "--addtofile"} {
				if strings.HasPrefix(managed, flag) {
					return fmt.Errorf("use name_format or playlist_name_format instead of %s in extra_args", flag)
				}
			}
		}
	}
	return nil
}
