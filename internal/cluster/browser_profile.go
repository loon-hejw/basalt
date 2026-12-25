package cluster

import (
	"cmp"
	"context"
	"database/sql"
	"net/http"
	"time"

	"github.com/hejw/basalt/internal/driver"
)

const browserProfileSchema = `
CREATE TABLE IF NOT EXISTS lksb_browser_profiles (
 tenant text NOT NULL,
 owner text NOT NULL,
 id text NOT NULL,
 object_key text NOT NULL DEFAULT '',
 sha256 text NOT NULL DEFAULT '',
 locked_by text NOT NULL DEFAULT '',
 locked_at timestamptz,
 updated_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(tenant, owner, id)
);
`

type BrowserProfile struct {
	ID        string     `json:"id"`
	Tenant    string     `json:"tenant,omitempty"`
	Owner     string     `json:"owner,omitempty"`
	ObjectKey string     `json:"object_key,omitempty"`
	SHA256    string     `json:"sha256,omitempty"`
	LockedBy  string     `json:"locked_by,omitempty"`
	LockedAt  *time.Time `json:"locked_at,omitempty"`
	UpdatedAt time.Time  `json:"updated_at"`
}

const bpCols = `id,tenant,owner,object_key,sha256,locked_by,locked_at,updated_at`

func scanBP(row scanner) (BrowserProfile, error) {
	var bp BrowserProfile
	return bp, row.Scan(&bp.ID, &bp.Tenant, &bp.Owner, &bp.ObjectKey, &bp.SHA256, &bp.LockedBy, &bp.LockedAt, &bp.UpdatedAt)
}

func (s store) listBrowserProfiles(ctx context.Context, p Principal) ([]BrowserProfile, error) {
	return querySlice(ctx, s.db, `SELECT `+bpCols+` FROM lksb_browser_profiles
		WHERE tenant=$1 AND owner=$2 ORDER BY updated_at DESC LIMIT 200`,
		func(rows *sql.Rows) (BrowserProfile, error) { return scanBP(rows) }, p.Tenant, p.Owner)
}

func (s store) acquireBrowserProfile(ctx context.Context, p Principal, profileID, sandboxID, mode string) (BrowserProfile, error) {
	if err := driver.ValidateBrowserProfile(&driver.BrowserProfileRef{ID: profileID, Mode: mode}); err != nil {
		return BrowserProfile{}, problem(400, err.Error())
	}
	mode = cmp.Or(mode, "rw")
	var bp BrowserProfile
	err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO lksb_browser_profiles(tenant,owner,id) VALUES($1,$2,$3) ON CONFLICT DO NOTHING`,
			p.Tenant, p.Owner, profileID); err != nil {
			return err
		}
		var err error
		if bp, err = scanBP(tx.QueryRowContext(ctx, `SELECT `+bpCols+` FROM lksb_browser_profiles WHERE tenant=$1 AND owner=$2 AND id=$3 FOR UPDATE`,
			p.Tenant, p.Owner, profileID)); err != nil {
			return err
		}
		if mode == "rw" {
			if bp.LockedBy != "" && bp.LockedBy != sandboxID {
				return problem(http.StatusConflict, "browser profile is currently locked by another rw session")
			}
			now := time.Now().UTC()
			if _, err := tx.ExecContext(ctx, `UPDATE lksb_browser_profiles SET locked_by=$4, locked_at=$5 WHERE tenant=$1 AND owner=$2 AND id=$3`,
				p.Tenant, p.Owner, profileID, sandboxID, now); err != nil {
				return err
			}
			bp.LockedBy, bp.LockedAt = sandboxID, &now
		}
		return nil
	})
	return bp, err
}

func (s store) commitBrowserProfile(ctx context.Context, p Principal, profileID, sandboxID, objectKey, sha string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE lksb_browser_profiles
		SET object_key=$4, sha256=$5, locked_by='', locked_at=NULL, updated_at=now()
		WHERE tenant=$1 AND owner=$2 AND id=$3 AND (locked_by=$6 OR locked_by='')`,
		p.Tenant, p.Owner, profileID, objectKey, sha, sandboxID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return problem(http.StatusConflict, "browser profile lease is not held by this sandbox")
	}
	return nil
}

func (s store) releaseBrowserProfile(ctx context.Context, p Principal, profileID, sandboxID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE lksb_browser_profiles SET locked_by='', locked_at=NULL
		WHERE tenant=$1 AND owner=$2 AND id=$3 AND locked_by=$4`, p.Tenant, p.Owner, profileID, sandboxID)
	return err
}

func (s store) deleteBrowserProfile(ctx context.Context, p Principal, profileID string) error {
	var lockedBy string
	err := s.db.QueryRowContext(ctx, `SELECT locked_by FROM lksb_browser_profiles WHERE tenant=$1 AND owner=$2 AND id=$3`,
		p.Tenant, p.Owner, profileID).Scan(&lockedBy)
	if err != nil {
		return notFoundErr(err, "browser profile not found")
	}
	if lockedBy != "" {
		return problem(http.StatusConflict, "browser profile is in use by an active session")
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM lksb_browser_profiles WHERE tenant=$1 AND owner=$2 AND id=$3 AND locked_by=''`,
		p.Tenant, p.Owner, profileID)
	return err
}

func (s *server) listBrowserProfiles(w http.ResponseWriter, r *http.Request, p Principal) error {
	st, err := s.pgStore()
	if err != nil {
		return err
	}
	list, err := st.listBrowserProfiles(r.Context(), p)
	if err != nil {
		return err
	}
	jsonReply(w, http.StatusOK, map[string]any{"profiles": list})
	return nil
}

func (s *server) deleteBrowserProfile(w http.ResponseWriter, r *http.Request, p Principal) error {
	profileID := r.PathValue("id")
	if err := driver.ValidateBrowserProfile(&driver.BrowserProfileRef{ID: profileID}); err != nil {
		return problem(400, err.Error())
	}
	st, err := s.pgStore()
	if err != nil {
		return err
	}
	if err := st.deleteBrowserProfile(r.Context(), p, profileID); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
