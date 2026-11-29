package vulndb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

type nvdResponse struct {
	ResultsPerPage  int                `json:"resultsPerPage"`
	StartIndex      int                `json:"startIndex"`
	TotalResults    int                `json:"totalResults"`
	Vulnerabilities []nvdVulnerability `json:"vulnerabilities"`
}

type nvdVulnerability struct {
	CVE json.RawMessage `json:"cve"`
}

type nvdRecord struct {
	ID string `json:"id"`
}

// UpdateNVD fetches all first-run records or updates modified records since the last successful run.
func (m *Manager) UpdateNVD(ctx context.Context) error {
	if err := m.ensureOpen(); err != nil {
		return err
	}
	if err := os.MkdirAll(m.nvdDirectory(), 0700); err != nil {
		return err
	}
	old, err := readNVDRecords(m.nvdFile(), m.config.MaxFileSize)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read existing NVD data: %w", err)
	}
	updated := make(map[string]json.RawMessage, len(old))
	for id, data := range old {
		updated[id] = data
	}
	since, hasExisting, err := m.nvdSince()
	if err != nil {
		return fmt.Errorf("read NVD update time: %w", err)
	}
	now := m.config.Now().UTC().Truncate(time.Second)
	if !hasExisting {
		if err := m.fetchNVDWindow(ctx, updated, time.Time{}, now, false); err != nil {
			return m.updateDeferred(err)
		}
	} else if now.Before(since) {
		return nil
	} else if now.After(since) {
		for start := since; start.Before(now); {
			end := start.AddDate(0, 0, 120)
			if end.After(now) {
				end = now
			}
			if err := m.fetchNVDWindow(ctx, updated, start, end, true); err != nil {
				return m.updateDeferred(err)
			}
			start = end
		}
	}
	if len(updated) == 0 {
		return errors.New("NVD update returned no valid CVE records")
	}
	ids := make([]string, 0, len(updated))
	for id := range updated {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	records := make([]json.RawMessage, 0, len(ids))
	for _, id := range ids {
		records = append(records, updated[id])
	}
	data, err := json.Marshal(records)
	if err != nil {
		return fmt.Errorf("encode NVD data: %w", err)
	}
	if int64(len(data)) > m.config.MaxFileSize {
		return errors.New("NVD data exceeds configured file size limit")
	}
	if err := atomicWrite(m.nvdFile(), data, 0600); err != nil {
		return fmt.Errorf("install NVD data: %w", err)
	}
	if err := m.writeTimestamp(m.nvdDirectory(), now); err != nil {
		return fmt.Errorf("write NVD update time: %w", err)
	}
	return nil
}

func readNVDRecords(path string, max int64) (map[string]json.RawMessage, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > max {
		return nil, errors.New("existing NVD data exceeds configured file size limit")
	}
	var records []json.RawMessage
	decoder := json.NewDecoder(io.LimitReader(file, max+1))
	if err := decoder.Decode(&records); err != nil {
		return nil, err
	}
	out := make(map[string]json.RawMessage, len(records))
	for _, raw := range records {
		var record nvdRecord
		if err := json.Unmarshal(raw, &record); err != nil || strings.TrimSpace(record.ID) == "" {
			return nil, errors.New("existing NVD data contains a CVE without an id")
		}
		out[record.ID] = append(json.RawMessage(nil), raw...)
	}
	return out, nil
}

func (m *Manager) fetchNVDWindow(ctx context.Context, records map[string]json.RawMessage, start, end time.Time, incremental bool) error {
	startIndex := 0
	total := -1
	for total < 0 || startIndex < total {
		if err := m.waitNVDPermit(ctx); err != nil {
			return err
		}
		query := url.Values{"resultsPerPage": {strconv.Itoa(pageSize)}, "startIndex": {strconv.Itoa(startIndex)}}
		if incremental {
			query.Set("lastModStartDate", start.UTC().Format("2006-01-02T15:04:05.000"))
			query.Set("lastModEndDate", end.UTC().Format("2006-01-02T15:04:05.000"))
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, m.config.NVDSource+"?"+query.Encode(), nil)
		if err != nil {
			return err
		}
		request.Header.Set("Accept", "application/json")
		if key := strings.TrimSpace(m.config.NVDAPIKey); key != "" {
			request.Header.Set("apiKey", key)
		}
		response, err := m.config.HTTPClient.Do(request)
		if err != nil {
			return err
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, 64<<20))
		closeErr := response.Body.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		if response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusTooManyRequests {
			log.Printf("WARN NVD request deferred after HTTP %d; it will retry on the next cve_update run", response.StatusCode)
			return fmt.Errorf("%w: NVD returned HTTP %d", ErrDeferred, response.StatusCode)
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return fmt.Errorf("NVD returned HTTP %d", response.StatusCode)
		}
		var page nvdResponse
		if err := json.Unmarshal(body, &page); err != nil {
			return fmt.Errorf("decode NVD response: %w", err)
		}
		if page.StartIndex != startIndex || page.ResultsPerPage < 0 || page.TotalResults < 0 {
			return errors.New("NVD returned inconsistent pagination metadata")
		}
		if total < 0 {
			total = page.TotalResults
		} else if total != page.TotalResults {
			total = page.TotalResults
		}
		if len(page.Vulnerabilities) == 0 && startIndex < total {
			return errors.New("NVD returned an empty page before totalResults")
		}
		for _, vulnerability := range page.Vulnerabilities {
			if len(vulnerability.CVE) == 0 || !json.Valid(vulnerability.CVE) {
				continue
			}
			var record nvdRecord
			if err := json.Unmarshal(vulnerability.CVE, &record); err != nil || strings.TrimSpace(record.ID) == "" {
				continue
			}
			records[record.ID] = append(json.RawMessage(nil), vulnerability.CVE...)
		}
		startIndex += len(page.Vulnerabilities)
		if len(page.Vulnerabilities) == 0 || startIndex >= total {
			break
		}
	}
	return nil
}

func (m *Manager) waitNVDPermit(ctx context.Context) error {
	limit := 5
	if strings.TrimSpace(m.config.NVDAPIKey) != "" {
		limit = 50
	}
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return ErrClosed
		}
		now := m.config.Now()
		kept := m.requests[:0]
		for _, stamp := range m.requests {
			if now.Sub(stamp) < nvdRateWindow {
				kept = append(kept, stamp)
			}
		}
		m.requests = kept
		if len(m.requests) < limit {
			m.requests = append(m.requests, now)
			m.mu.Unlock()
			return nil
		}
		wait := m.requests[0].Add(nvdRateWindow).Sub(now)
		m.mu.Unlock()
		if wait < 0 {
			wait = 0
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
