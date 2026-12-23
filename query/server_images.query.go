package query

import (
	"fmt"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/structs"
)

// Golden images per server (APL-1017).

func nilIfBlank(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

// ReplaceServerImages stores the images a host reported, replacing the
// previous report. Duplicate name+version pairs keep the first.
func ReplaceServerImages(engine db.Queryable, serverID int, imgs []structs.ServerImage, at time.Time) error {
	if _, err := serverExec(engine, sq.Delete("server_images").Where(sq.Eq{"server_id": serverID})); err != nil {
		return err
	}
	seen := map[string]bool{}
	q := sq.Insert("server_images").Columns("server_id", "name", "version", "os", "path", "sha256", "size_bytes",
		"built_at", "observed_at")
	n := 0
	for _, im := range imgs {
		key := im.Name + "\x00" + im.Version
		if im.Name == "" || seen[key] {
			continue
		}
		seen[key] = true
		var built any
		if im.BuiltAt != nil {
			built = im.BuiltAt.UTC()
		}
		q = q.Values(serverID, truncateStr(im.Name, 128), truncateStr(im.Version, 64), nilIfBlank(deref(im.OS)),
			nilIfBlank(truncateStr(deref(im.Path), 512)), nilIfBlank(deref(im.SHA256)), im.SizeBytes, built, at.UTC())
		n++
	}
	if n == 0 {
		return nil
	}
	_, err := serverExec(engine, q)
	return err
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func truncateStr(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// ListServerImages lists a server's images, by name then newest first.
func ListServerImages(engine db.Queryable, serverID int) ([]structs.ServerImage, error) {
	rows, err := engine.Query(`SELECT name, version, os, path, sha256, size_bytes, built_at, observed_at
		FROM server_images WHERE server_id = ? ORDER BY name, built_at DESC, version DESC`, serverID)
	if err != nil {
		return nil, fmt.Errorf("failed to list images: %w", err)
	}
	defer rows.Close()
	out := []structs.ServerImage{}
	for rows.Next() {
		var im structs.ServerImage
		if err := rows.Scan(&im.Name, &im.Version, &im.OS, &im.Path, &im.SHA256, &im.SizeBytes, &im.BuiltAt, &im.ObservedAt); err != nil {
			return nil, err
		}
		out = append(out, im)
	}
	return out, rows.Err()
}

// ListImageNamesByServer maps every server to its distinct image names.
func ListImageNamesByServer(engine db.Queryable) (map[int][]string, error) {
	rows, err := engine.Query("SELECT DISTINCT server_id, name FROM server_images ORDER BY server_id, name")
	if err != nil {
		return nil, fmt.Errorf("failed to list image names: %w", err)
	}
	defer rows.Close()
	out := map[int][]string{}
	for rows.Next() {
		var id int
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = append(out[id], name)
	}
	return out, rows.Err()
}

// ImagesInUse counts the Lattice VMs (not destroyed) on a server per image.
func ImagesInUse(engine db.Queryable, serverID int) (map[string]int, error) {
	rows, err := engine.Query("SELECT image, COUNT(*) FROM vms WHERE server_id = ? AND status <> 'destroyed' GROUP BY image", serverID)
	if err != nil {
		return nil, fmt.Errorf("failed to count vm images: %w", err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var name string
		var n int
		if err := rows.Scan(&name, &n); err != nil {
			return nil, err
		}
		out[name] = n
	}
	return out, rows.Err()
}
