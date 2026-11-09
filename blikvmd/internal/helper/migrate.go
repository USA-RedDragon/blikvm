package helper

import (
	"errors"
	"fmt"
	"os"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/sysconf"
)

// legacyFile is a JSON file of earlier builds and the YAML file that
// replaces it.
type legacyFile struct {
	json, yaml string
	mode       os.FileMode
	settings   bool
	// convert decodes and validates the JSON and returns the YAML.
	convert func([]byte) ([]byte, error)
}

func legacyFiles() []legacyFile {
	return []legacyFile{
		{LegacySettingsFile, SettingsFile, 0o640, true, func(b []byte) ([]byte, error) {
			s, err := sysconf.DecodeLegacy(b)
			return sysconf.Marshal(s), err
		}},
		{LegacySecretsFile, SecretsFile, 0o600, false, func(b []byte) ([]byte, error) {
			s, err := sysconf.DecodeLegacySecrets(b)
			return sysconf.Marshal(s), err
		}},
		{LegacyPendingFile, PendingFile, 0o600, false, func(b []byte) ([]byte, error) {
			p, err := decodePending(b, sysconf.DecodeJSON)
			if err != nil {
				return nil, err
			}
			return sysconf.Marshal(p), nil
		}},
	}
}

// migrateJSON converts the JSON settings files of earlier builds to YAML:
// it validates each one, writes the YAML file atomically and removes the
// JSON file. A JSON file next to an existing YAML file is stale and is
// removed. A JSON file that does not decode is left in place for a person
// to look at, and the YAML file is not written.
func (h *Helper) migrateJSON() error {
	var errs []error
	for _, f := range legacyFiles() {
		if err := h.migrateOne(f); err != nil {
			errs = append(errs, fmt.Errorf("converting %s: %w", f.json, err))
		}
	}
	return errors.Join(errs...)
}

func (h *Helper) migrateOne(f legacyFile) error {
	oldPath, newPath := h.paths.P(f.json), h.paths.P(f.yaml)
	b, err := os.ReadFile(oldPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := os.Stat(newPath); err == nil {
		h.log.Warn("removing a JSON settings file that a YAML file replaces", "file", f.json, "yaml", f.yaml)
		return h.removeSynced(oldPath)
	}
	y, err := f.convert(b)
	if err != nil {
		return err
	}
	gid := -1
	if f.settings {
		gid = h.SettingsGID
	}
	if err := h.writeFile(newPath, y, f.mode, -1, gid); err != nil {
		return err
	}
	h.log.Info("converted a JSON settings file to YAML", "from", f.json, "to", f.yaml)
	return h.removeSynced(oldPath)
}

func (h *Helper) removeSynced(path string) error {
	if err := os.Remove(path); err != nil {
		return err
	}
	return sysconf.SyncDir(h.paths.P(SystemDir))
}
