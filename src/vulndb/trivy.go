package vulndb

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const TrivyLayerMediaType = "application/vnd.aquasec.trivy.db.layer.v1.tar+gzip"

type trivyMetadata struct {
	NextUpdate json.RawMessage `json:"NextUpdate"`
}

// UpdateTrivy atomically installs the Trivy database when its stored NextUpdate has passed.
func (m *Manager) UpdateTrivy(ctx context.Context) error {
	if err := m.ensureOpen(); err != nil {
		return err
	}
	if !m.config.Trivy.Enabled {
		return nil
	}
	if m.config.OCIPuller == nil {
		return errors.New("trivy OCI puller is not configured")
	}
	if next, err := trivyNextUpdate(m.trivyDirectory()); err == nil && m.config.Now().Before(next) {
		if info, statErr := os.Stat(filepath.Join(m.trivyDirectory(), "trivy.db")); statErr == nil && info.Mode().IsRegular() && info.Size() > 0 {
			return nil
		}
	}
	parent := filepath.Dir(m.trivyDirectory())
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	reader, err := m.config.OCIPuller.PullLayer(ctx, m.config.Trivy.Source, TrivyLayerMediaType)
	if err != nil {
		return fmt.Errorf("pull Trivy OCI layer: %w", err)
	}
	if reader == nil {
		return errors.New("trivy OCI puller returned an empty layer reader")
	}
	defer reader.Close()
	tempArchive, err := os.CreateTemp(parent, ".trivy-layer-*.tmp")
	if err != nil {
		return err
	}
	archivePath := tempArchive.Name()
	defer os.Remove(archivePath)
	if _, err := io.Copy(tempArchive, io.LimitReader(reader, m.config.MaxFileSize+1)); err != nil {
		_ = tempArchive.Close()
		return err
	}
	if info, err := tempArchive.Stat(); err != nil {
		_ = tempArchive.Close()
		return err
	} else if info.Size() > m.config.MaxFileSize {
		_ = tempArchive.Close()
		return errors.New("trivy OCI layer exceeds configured size limit")
	}
	if err := tempArchive.Sync(); err != nil {
		_ = tempArchive.Close()
		return err
	}
	if err := tempArchive.Close(); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".trivy-stage-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := extractTrivyLayer(archivePath, stage, m.config.MaxFileSize); err != nil {
		return err
	}
	metadataData, err := os.ReadFile(filepath.Join(stage, "metadata.json"))
	if err != nil {
		return err
	}
	var metadata trivyMetadata
	if err := json.Unmarshal(metadataData, &metadata); err != nil {
		return fmt.Errorf("decode trivy metadata: %w", err)
	}
	if _, err := parseNextUpdate(metadata.NextUpdate); err != nil {
		return fmt.Errorf("validate trivy metadata NextUpdate: %w", err)
	}
	if info, err := os.Stat(filepath.Join(stage, "trivy.db")); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return errors.New("trivy layer does not contain a non-empty regular trivy.db")
	}
	if err := m.writeTimestamp(stage, m.config.Now()); err != nil {
		return err
	}
	return replaceDirectory(stage, m.trivyDirectory())
}

func extractTrivyLayer(archivePath, destination string, maxFile int64) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		return fmt.Errorf("open trivy gzip layer: %w", err)
	}
	defer gz.Close()
	reader := tar.NewReader(gz)
	written := map[string]bool{}
	var total int64
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read trivy tar layer: %w", err)
		}
		clean := filepath.Clean(filepath.FromSlash(header.Name))
		if clean == "." || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("unsafe trivy layer path %q", header.Name)
		}
		base := filepath.Base(clean)
		if base != "trivy.db" && base != "metadata.json" {
			continue
		}
		if written[base] {
			return fmt.Errorf("trivy layer contains duplicate %s", base)
		}
		if header.Typeflag != tar.TypeReg && header.Typeflag != 0 {
			return fmt.Errorf("trivy layer entry %s is not a regular file", base)
		}
		if header.Size <= 0 || header.Size > maxFile || total+header.Size > maxFile {
			return fmt.Errorf("trivy layer entry %s exceeds size limits or is empty", base)
		}
		out, err := os.OpenFile(filepath.Join(destination, base), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		copied, copyErr := io.CopyN(out, reader, header.Size)
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if copied != header.Size {
			return io.ErrUnexpectedEOF
		}
		written[base] = true
		total += copied
	}
	if !written["trivy.db"] || !written["metadata.json"] {
		return errors.New("trivy layer is missing trivy.db or metadata.json")
	}
	return nil
}

func replaceDirectory(stage, target string) error {
	backup := target + ".old-" + fmt.Sprint(time.Now().UTC().UnixNano())
	if _, err := os.Lstat(target); err == nil {
		if err := os.Rename(target, backup); err != nil {
			return fmt.Errorf("stage previous Trivy database: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(stage, target); err != nil {
		if _, backupErr := os.Lstat(backup); backupErr == nil {
			if restoreErr := os.Rename(backup, target); restoreErr != nil {
				return fmt.Errorf("install new Trivy database: %v; restore previous database: %w", err, restoreErr)
			}
		}
		return fmt.Errorf("install new Trivy database: %w", err)
	}
	if _, err := os.Lstat(backup); err == nil {
		if err := os.RemoveAll(backup); err != nil {
			log.Printf("WARN could not remove previous Trivy database directory %s: %v", filepath.Base(backup), err)
		}
	}
	return nil
}

func trivyNextUpdate(directory string) (time.Time, error) {
	data, err := os.ReadFile(filepath.Join(directory, "metadata.json"))
	if err != nil {
		return time.Time{}, err
	}
	var metadata trivyMetadata
	if err := json.Unmarshal(data, &metadata); err != nil {
		return time.Time{}, err
	}
	return parseNextUpdate(metadata.NextUpdate)
}

func parseNextUpdate(raw json.RawMessage) (time.Time, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return time.Time{}, errors.New("NextUpdate is missing")
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.999999999Z07:00"} {
			if stamp, err := time.Parse(layout, text); err == nil {
				return stamp.UTC(), nil
			}
		}
	}
	return time.Time{}, errors.New("NextUpdate is not an RFC 3339 timestamp")
}
