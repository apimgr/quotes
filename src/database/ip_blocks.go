package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
)

// IPBlockType identifies an IP block's lifetime policy.
type IPBlockType string

const IPBlockTemporary IPBlockType = "temporary"

// IPBlock is a persisted automatic temporary block. Permanent blocks are configuration-only.
type IPBlock struct {
	IP           string      `json:"ip"`
	CIDR         string      `json:"cidr,omitempty"`
	Type         IPBlockType `json:"type"`
	Reason       string      `json:"reason"`
	BlockedAt    time.Time   `json:"blocked_at"`
	ExpiresAt    *time.Time  `json:"expires_at,omitempty"`
	OffenseCount int         `json:"offense_count"`
	AutoBlocked  bool        `json:"auto_blocked"`
}

// PutTemporaryIPBlock inserts or extends a temporary block for one canonical IP address.
// Repeated offenses retain the original block time, extend expiry, and increment the offense count.
func (s *Store) PutTemporaryIPBlock(ctx context.Context, address netip.Addr, reason string, duration time.Duration, now time.Time) error {
	if s == nil {
		return errors.New("database is unavailable")
	}
	if !address.IsValid() || duration <= 0 {
		return errors.New("a valid IP address and positive block duration are required")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	address = address.Unmap()
	expires := now.Add(duration)
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, s.MapObjectNames(`INSERT INTO ip_blocks(ip,reason,blocked_at,expires_at,offense_count,auto_blocked) VALUES(?,?,?,?,1,TRUE) ON CONFLICT(ip) DO UPDATE SET reason=excluded.reason,expires_at=CASE WHEN ip_blocks.expires_at>excluded.expires_at THEN ip_blocks.expires_at ELSE excluded.expires_at END,offense_count=ip_blocks.offense_count+1,auto_blocked=TRUE`), address.String(), strings.TrimSpace(reason), now.Unix(), expires.Unix())
		if err != nil {
			return fmt.Errorf("save temporary IP block: %w", err)
		}
		return nil
	})
}

// IsIPBlocked checks whether an address has a currently active persisted temporary block.
func (s *Store) IsIPBlocked(ctx context.Context, address netip.Addr, now time.Time) (bool, error) {
	if s == nil {
		return false, errors.New("database is unavailable")
	}
	if !address.IsValid() {
		return false, errors.New("valid IP address is required")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	read, err := s.Read(ctx)
	if err != nil {
		return false, err
	}
	var count int
	err = read.QueryRowContext(ctx, s.MapObjectNames(`SELECT COUNT(*) FROM ip_blocks WHERE ip=? AND expires_at>?`), address.Unmap().String(), now.UTC().Unix()).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("check temporary IP block: %w", err)
	}
	return count > 0, nil
}

// LoadTemporaryIPBlocks drops expired rows before returning the active persisted blocks.
func (s *Store) LoadTemporaryIPBlocks(ctx context.Context, now time.Time) ([]IPBlock, error) {
	if s == nil {
		return nil, errors.New("database is unavailable")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if _, err := s.ExpireIPBlocks(ctx, now); err != nil {
		return nil, err
	}
	read, err := s.Read(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := read.QueryContext(ctx, s.MapObjectNames(`SELECT ip,reason,blocked_at,expires_at,offense_count,auto_blocked FROM ip_blocks WHERE expires_at>? ORDER BY blocked_at,ip`), now.Unix())
	if err != nil {
		return nil, fmt.Errorf("load temporary IP blocks: %w", err)
	}
	defer rows.Close()
	blocks := make([]IPBlock, 0)
	for rows.Next() {
		var block IPBlock
		var blockedAt, expiresAt int64
		if err := rows.Scan(&block.IP, &block.Reason, &blockedAt, &expiresAt, &block.OffenseCount, &block.AutoBlocked); err != nil {
			return nil, fmt.Errorf("scan temporary IP block: %w", err)
		}
		block.Type = IPBlockTemporary
		block.BlockedAt = time.Unix(blockedAt, 0).UTC()
		expires := time.Unix(expiresAt, 0).UTC()
		block.ExpiresAt = &expires
		blocks = append(blocks, block)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read temporary IP blocks: %w", err)
	}
	return blocks, nil
}

// ExpireIPBlocks removes temporary block rows whose expiry is at or before now.
func (s *Store) ExpireIPBlocks(ctx context.Context, now time.Time) (int64, error) {
	if s == nil {
		return 0, errors.New("database is unavailable")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var deleted int64
	err := s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, s.MapObjectNames(`DELETE FROM ip_blocks WHERE expires_at<=?`), now.UTC().Unix())
		if err != nil {
			return fmt.Errorf("expire temporary IP blocks: %w", err)
		}
		deleted, err = result.RowsAffected()
		return err
	})
	return deleted, err
}

// DeleteIPBlock removes one temporary block by canonical IP address.
func (s *Store) DeleteIPBlock(ctx context.Context, address netip.Addr) error {
	if s == nil {
		return errors.New("database is unavailable")
	}
	if !address.IsValid() {
		return errors.New("valid IP address is required")
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, s.MapObjectNames(`DELETE FROM ip_blocks WHERE ip=?`), address.Unmap().String())
		if err != nil {
			return fmt.Errorf("delete temporary IP block: %w", err)
		}
		return nil
	})
}
