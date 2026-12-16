package main

// POST /technician/beacons/delete   body: {"id": 3, "location_id": 1}
// Header: Authorization: Bearer <token>   (technicians only)
//
// Deletes one beacon from indoor_nav_locations.beacons, together with the shop or
// facility it marks (if any), so the place also disappears from the passenger search.
// Who is allowed is decided by the existing /technician/access route, so this
// file uses exactly the same sign-in rules as the rest of the technician panel.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

// Asks this same server's /technician/access whether the token belongs to a technician.
func isTechnicianToken(ctx context.Context, authHeader string) bool {
	if authHeader == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:8080/technician/access", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", authHeader)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var body struct {
		Authorized bool `json:"authorized"`
	}
	return json.NewDecoder(resp.Body).Decode(&body) == nil && body.Authorized
}

func deleteBeaconHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fail := func(status int, msg string) {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": msg})
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			fail(http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		if !isTechnicianToken(r.Context(), r.Header.Get("Authorization")) {
			fail(http.StatusForbidden, "Only technicians can delete beacons. Sign in again.")
			return
		}

		var in struct {
			ID         int64 `json:"id"`
			LocationID int64 `json:"location_id"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.ID <= 0 || in.LocationID <= 0 {
			fail(http.StatusBadRequest, "Missing beacon id or location id.")
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			fail(http.StatusInternalServerError, "Database error.")
			return
		}
		defer tx.Rollback()

		// The beacon, and the walking point it is linked to
		var floor int64
		var linked sql.NullInt64
		err = tx.QueryRowContext(ctx, `SELECT floor_id, navigation_node_id FROM indoor_nav_locations.beacons
			WHERE beacon_id = ? AND location_id = ?`, in.ID, in.LocationID).Scan(&floor, &linked)
		if err == sql.ErrNoRows {
			fail(http.StatusNotFound, "This beacon no longer exists. Pull down to refresh.")
			return
		}
		if err != nil {
			log.Printf("Delete beacon %d read: %v", in.ID, err)
			fail(http.StatusInternalServerError, "Database error.")
			return
		}

		// Walking points whose shop/facility belongs to this beacon:
		//  - the point made by "Make this beacon a place" (code PLACE_B<id>);
		//  - the beacon's own linked point, if it carries a place and no other beacon uses it.
		var placeNodes []int64
		var pn int64
		if e := tx.QueryRowContext(ctx, `SELECT node_id FROM indoor_nav_locations.navigation_nodes
			WHERE location_id = ? AND node_code = ?`, in.LocationID, fmt.Sprintf("PLACE_B%d", in.ID)).Scan(&pn); e == nil {
			placeNodes = append(placeNodes, pn)
		}
		if linked.Valid && linked.Int64 != pn {
			var places, others int
			_ = tx.QueryRowContext(ctx, `SELECT
				(SELECT COUNT(*) FROM indoor_nav_locations.stores WHERE navigation_node_id = ?) +
				(SELECT COUNT(*) FROM indoor_nav_locations.facilities WHERE navigation_node_id = ?)`,
				linked.Int64, linked.Int64).Scan(&places)
			_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM indoor_nav_locations.beacons
				WHERE navigation_node_id = ? AND beacon_id <> ?`, linked.Int64, in.ID).Scan(&others)
			if places > 0 && others == 0 {
				placeNodes = append(placeNodes, linked.Int64)
			}
		}

		// 1) the beacon
		if _, err = tx.ExecContext(ctx, "DELETE FROM indoor_nav_locations.beacons WHERE beacon_id = ? AND location_id = ?",
			in.ID, in.LocationID); err != nil {
			log.Printf("Delete beacon %d failed: %v", in.ID, err)
			fail(http.StatusInternalServerError, "Could not delete the beacon. Check the server terminal.")
			return
		}
		// 2) its shop/facility, so it disappears from the passenger search; its paths; the point itself (deactivated)
		for _, node := range placeNodes {
			for _, q := range []string{
				"DELETE FROM indoor_nav_locations.stores WHERE navigation_node_id = ?",
				"DELETE FROM indoor_nav_locations.facilities WHERE navigation_node_id = ?",
				"DELETE FROM indoor_nav_locations.navigation_edges WHERE from_node_id = ? OR to_node_id = ?",
				"UPDATE indoor_nav_locations.navigation_nodes SET is_active = 0 WHERE node_id = ?",
			} {
				args := []any{node}
				if strings.Contains(q, "OR to_node_id") {
					args = append(args, node)
				}
				if _, err = tx.ExecContext(ctx, q, args...); err != nil {
					log.Printf("Delete beacon %d place cleanup: %v", in.ID, err)
					fail(http.StatusInternalServerError, "Could not remove the beacon's place. Check the server terminal.")
					return
				}
			}
		}
		if err = tx.Commit(); err != nil {
			fail(http.StatusInternalServerError, "Database error.")
			return
		}
		log.Printf("Beacon %d deleted (location %d)", in.ID, in.LocationID)
		_ = json.NewEncoder(w).Encode(map[string]any{"deleted": true, "id": in.ID})
	}
}
