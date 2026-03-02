package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"cs2-analytics/internal/dbconn"
	"cs2-analytics/internal/migrations"
	_ "modernc.org/sqlite"
)

type healthResponse struct {
	Status string `json:"status"`
	App    string `json:"app"`
}

var sqlDialect = dbconn.DialectSQLite

func main() {
	addr := envOrDefault("APP_ADDR", ":8080")

	db, dialect, dbTarget, err := dbconn.OpenFromEnv("stats.db")
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	defer db.Close()
	sqlDialect = dialect
	db.SetMaxOpenConns(1)

	if dialect == dbconn.DialectSQLite {
		if _, err := execDB(db, `PRAGMA foreign_keys = ON`); err != nil {
			log.Fatalf("enable foreign keys: %v", err)
		}
		if _, err := execDB(db, `PRAGMA busy_timeout = 5000`); err != nil {
			log.Fatalf("set busy_timeout: %v", err)
		}
		if _, err := execDB(db, `PRAGMA journal_mode = WAL`); err != nil {
			log.Fatalf("set journal_mode: %v", err)
		}
		if _, err := execDB(db, `PRAGMA synchronous = NORMAL`); err != nil {
			log.Fatalf("set synchronous: %v", err)
		}
	}

	if err := migrations.Apply(db, dialect); err != nil {
		log.Fatalf("apply migrations: %v", err)
	}
	if err := bootstrapDefaultTeam(db); err != nil {
		log.Fatalf("bootstrap default team: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(healthResponse{
			Status: "ok",
			App:    "cs2-product-api",
		})
	})
	mux.HandleFunc("/app", handleAppPage)
	mux.HandleFunc("/v1/auth/login", handleAuthLogin(db))
	mux.HandleFunc("/v1/auth/logout", handleAuthLogout(db))
	mux.HandleFunc("/v1/auth/me", handleAuthMe(db))
	mux.HandleFunc("/v1/auth/change-password", handleAuthChangePassword(db))
	mux.HandleFunc("/v1/auth/refresh", handleAuthRefresh(db))
	mux.HandleFunc("/v1/teams/", teamRoutes(db))

	log.Printf("api listening on %s (db=%s driver=%s)", addr, dbTarget, dialect)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatalf("server error: %v", err)
	}
}

var roleRank = map[string]int{
	"viewer":  1,
	"analyst": 2,
	"coach":   3,
	"manager": 4,
	"owner":   5,
}

type loginRateState struct {
	Count        int
	WindowStart  time.Time
	BlockedUntil time.Time
}

var (
	loginRateMu sync.Mutex
	loginRate   = map[string]*loginRateState{}
)

func envOrDefault(k string, def string) string {
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	return v
}

func handleAuthLogin(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		clientKey := loginClientKey(r)
		if allowed, retryAfter := allowLoginAttempt(clientKey); !allowed {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many login attempts"})
			return
		}
		var in loginInput
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
			return
		}
		email := strings.ToLower(strings.TrimSpace(in.Email))
		if email == "" || in.Password == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "email and password are required"})
			return
		}

		var userID int64
		var passwordHash string
		err := queryRowDB(db, `SELECT id, password_hash FROM users WHERE LOWER(email) = LOWER(?)`, email).Scan(&userID, &passwordHash)
		if err != nil {
			if err == sql.ErrNoRows {
				recordLoginFailure(clientKey)
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid credentials"})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if !verifyPassword(passwordHash, in.Password) {
			recordLoginFailure(clientKey)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid credentials"})
			return
		}
		recordLoginSuccess(clientKey)
		if strings.HasPrefix(passwordHash, "sha256$") {
			_, _ = execDB(db, `UPDATE users SET password_hash = ? WHERE id = ?`, hashPassword(in.Password), userID)
		}

		token, err := randomToken(32)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot create session token"})
			return
		}
		expiresAt := sessionExpiryTime().Format(time.RFC3339)
		if _, err := execDB(db, `
			INSERT INTO app_sessions(user_id, token, expires_at)
			VALUES(?, ?, ?)
		`, userID, token, expiresAt); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		_ = recordAudit(db, nil, int64Ptr(userID), "auth.login", "user", strconv.FormatInt(userID, 10), map[string]any{
			"email": email,
		})

		writeJSON(w, http.StatusOK, map[string]any{
			"token":      token,
			"user_id":    userID,
			"expires_at": expiresAt,
		})
	}
}

func handleAuthLogout(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		token := extractToken(r)
		if token == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing session token"})
			return
		}
		if auth, ok := authenticateRequest(db, r); ok {
			_ = recordAudit(db, nil, int64Ptr(auth.UserID), "auth.logout", "user", strconv.FormatInt(auth.UserID, 10), nil)
		}
		_, _ = execDB(db, `DELETE FROM app_sessions WHERE token = ?`, token)
		writeJSON(w, http.StatusOK, map[string]string{"status": "logged_out"})
	}
}

func handleAuthMe(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		auth, ok := authenticateRequest(db, r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}

		rows, err := queryDB(db, `
			SELECT tm.team_id, tm.role
			FROM team_members tm
			WHERE tm.user_id = ?
			ORDER BY tm.team_id
		`, auth.UserID)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		defer rows.Close()

		teams := make([]map[string]any, 0)
		for rows.Next() {
			var teamID int64
			var role string
			if err := rows.Scan(&teamID, &role); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			teams = append(teams, map[string]any{
				"team_id": teamID,
				"role":    role,
			})
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"user_id": auth.UserID,
			"email":   auth.Email,
			"teams":   teams,
		})
	}
}

func handleAuthChangePassword(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		auth, ok := authenticateRequest(db, r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		var in changePasswordInput
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
			return
		}
		if len(strings.TrimSpace(in.NewPassword)) < 6 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "new_password must have at least 6 chars"})
			return
		}

		var stored string
		if err := queryRowDB(db, `SELECT password_hash FROM users WHERE id = ?`, auth.UserID).Scan(&stored); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if !verifyPassword(stored, in.CurrentPassword) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid current password"})
			return
		}

		if _, err := execDB(db, `UPDATE users SET password_hash = ? WHERE id = ?`, hashPassword(in.NewPassword), auth.UserID); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		_ = recordAudit(db, nil, int64Ptr(auth.UserID), "auth.change_password", "user", strconv.FormatInt(auth.UserID, 10), nil)
		writeJSON(w, http.StatusOK, map[string]string{"status": "password_updated"})
	}
}

func handleAuthRefresh(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		token := extractToken(r)
		if token == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing session token"})
			return
		}
		auth, ok := authenticateRequest(db, r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		expiresAt := sessionExpiryTime().Format(time.RFC3339)
		if _, err := execDB(db, `UPDATE app_sessions SET expires_at = ? WHERE token = ?`, expiresAt, token); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		_ = recordAudit(db, nil, int64Ptr(auth.UserID), "auth.refresh", "user", strconv.FormatInt(auth.UserID, 10), nil)
		writeJSON(w, http.StatusOK, map[string]any{
			"status":     "refreshed",
			"expires_at": expiresAt,
		})
	}
}

func handleCreateMember(db *sql.DB, actor authContext, teamID int64, w http.ResponseWriter, r *http.Request) {
	var in createMemberInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}
	in.Email = strings.ToLower(strings.TrimSpace(in.Email))
	in.FullName = strings.TrimSpace(in.FullName)
	in.Role = strings.ToLower(strings.TrimSpace(in.Role))
	if in.Email == "" || in.FullName == "" || in.Password == "" || in.Role == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "email, password, full_name and role are required"})
		return
	}
	if len(in.Password) < 6 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "password must have at least 6 chars"})
		return
	}
	if _, ok := roleRank[in.Role]; !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid role"})
		return
	}
	// manager cannot escalate to owner.
	if in.Role == "owner" {
		var actorRole string
		if err := queryRowDB(db, `SELECT role FROM team_members WHERE user_id = ? AND team_id = ?`, actor.UserID, teamID).Scan(&actorRole); err == nil {
			if actorRole != "owner" {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "only owner can assign owner role"})
				return
			}
		}
	}

	tx, err := db.Begin()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer tx.Rollback()

	var userID int64
	err = queryRowTx(tx, `SELECT id FROM users WHERE LOWER(email) = LOWER(?)`, in.Email).Scan(&userID)
	if err == sql.ErrNoRows {
		userID, err = insertIDTx(tx, `INSERT INTO users(email, password_hash, full_name) VALUES(?, ?, ?)`, in.Email, hashPassword(in.Password), in.FullName)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	} else if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	} else {
		if _, err := execTx(tx, `UPDATE users SET full_name = ?, password_hash = ? WHERE id = ?`, in.FullName, hashPassword(in.Password), userID); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}

	if _, err := execTx(tx, `
		INSERT INTO team_members(team_id, user_id, role)
		VALUES(?, ?, ?)
		ON CONFLICT(team_id, user_id) DO UPDATE SET role = excluded.role
	`, teamID, userID, in.Role); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if err := tx.Commit(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"user_id": userID,
		"team_id": teamID,
		"role":    in.Role,
		"email":   in.Email,
	})
	_ = recordAudit(db, int64Ptr(teamID), int64Ptr(actor.UserID), "member.upsert", "user", strconv.FormatInt(userID, 10), map[string]any{
		"role":  in.Role,
		"email": in.Email,
	})
}

func handleListMembers(db *sql.DB, teamID int64, w http.ResponseWriter) {
	rows, err := queryDB(db, `
		SELECT u.id, u.email, u.full_name, tm.role
		FROM team_members tm
		JOIN users u ON u.id = tm.user_id
		WHERE tm.team_id = ?
		ORDER BY tm.role DESC, u.email
	`, teamID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()

	items := make([]map[string]any, 0)
	for rows.Next() {
		var id int64
		var email, fullName, role string
		if err := rows.Scan(&id, &email, &fullName, &role); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		items = append(items, map[string]any{
			"user_id":   id,
			"email":     email,
			"full_name": fullName,
			"role":      role,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"team_id": teamID,
		"items":   items,
	})
}

func handleResetMemberPassword(db *sql.DB, actor authContext, teamID int64, targetUserID int64, w http.ResponseWriter, r *http.Request) {
	var body struct {
		NewPassword string `json:"new_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}
	body.NewPassword = strings.TrimSpace(body.NewPassword)
	if len(body.NewPassword) < 6 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "new_password must have at least 6 chars"})
		return
	}

	var actorRole string
	if err := queryRowDB(db, `SELECT role FROM team_members WHERE team_id = ? AND user_id = ?`, teamID, actor.UserID).Scan(&actorRole); err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		return
	}

	var targetRole string
	err := queryRowDB(db, `SELECT role FROM team_members WHERE team_id = ? AND user_id = ?`, teamID, targetUserID).Scan(&targetRole)
	if err != nil {
		if err == sql.ErrNoRows {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "target user is not in this team"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	if actorRole != "owner" && targetRole == "owner" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "only owner can reset owner password"})
		return
	}

	if _, err := execDB(db, `UPDATE users SET password_hash = ? WHERE id = ?`, hashPassword(body.NewPassword), targetUserID); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	_, _ = execDB(db, `DELETE FROM app_sessions WHERE user_id = ?`, targetUserID)
	_ = recordAudit(db, int64Ptr(teamID), int64Ptr(actor.UserID), "member.reset_password", "user", strconv.FormatInt(targetUserID, 10), map[string]any{
		"sessions_revoked": true,
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"team_id":          teamID,
		"target_user_id":   targetUserID,
		"status":           "password_reset",
		"sessions_revoked": true,
	})
}

func handleListAuditLogs(db *sql.DB, teamID int64, w http.ResponseWriter, r *http.Request) {
	from, to, action, actorUserID, limit := parseAuditFilters(r)
	items, err := fetchAuditLogs(db, teamID, from, to, action, actorUserID, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	outItems := make([]map[string]any, 0, len(items))
	for _, item := range items {
		outItems = append(outItems, map[string]any{
			"id":            item.ID,
			"team_id":       item.TeamID,
			"actor_user_id": item.ActorUserID,
			"action":        item.Action,
			"target_type":   item.TargetType,
			"target_id":     item.TargetID,
			"metadata":      item.Metadata,
			"created_at":    item.CreatedAt,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"team_id": teamID,
		"filters": map[string]any{
			"from":          from,
			"to":            to,
			"action":        action,
			"actor_user_id": actorUserID,
			"limit":         limit,
		},
		"items": outItems,
	})
}

func handleExportAuditLogsCSV(db *sql.DB, teamID int64, w http.ResponseWriter, r *http.Request) {
	from, to, action, actorUserID, limit := parseAuditFilters(r)
	items, err := fetchAuditLogs(db, teamID, from, to, action, actorUserID, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	filename := fmt.Sprintf("audit_logs_team_%d_%s.csv", teamID, time.Now().UTC().Format("20060102_150405"))
	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	cw := csv.NewWriter(w)
	defer cw.Flush()

	_ = cw.Write([]string{"id", "team_id", "actor_user_id", "action", "target_type", "target_id", "metadata_json", "created_at"})
	for _, item := range items {
		metadataJSON := ""
		if item.Metadata != nil {
			if b, err := json.Marshal(item.Metadata); err == nil {
				metadataJSON = string(b)
			}
		}
		_ = cw.Write([]string{
			strconv.FormatInt(item.ID, 10),
			item.TeamID,
			item.ActorUserID,
			item.Action,
			item.TargetType,
			item.TargetID,
			metadataJSON,
			item.CreatedAt,
		})
	}
}

type auditLogItem struct {
	ID          int64
	TeamID      string
	ActorUserID string
	Action      string
	TargetType  string
	TargetID    string
	Metadata    any
	CreatedAt   string
}

func parseAuditFilters(r *http.Request) (from, to, action, actorUserID string, limit int) {
	q := r.URL.Query()
	from = strings.TrimSpace(q.Get("from"))
	to = strings.TrimSpace(q.Get("to"))
	action = strings.TrimSpace(q.Get("action"))
	actorUserID = strings.TrimSpace(q.Get("actor_user_id"))
	limit = 100
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		if parsed, err := strconv.Atoi(rawLimit); err == nil && parsed > 0 && parsed <= 500 {
			limit = parsed
		}
	}
	return
}

func fetchAuditLogs(db *sql.DB, teamID int64, from, to, action, actorUserID string, limit int) ([]auditLogItem, error) {
	rows, err := queryDB(db, `
		SELECT id, team_id, actor_user_id, action, target_type, target_id, metadata_json, created_at
		FROM audit_logs
		WHERE team_id = ?
		  AND (? = '' OR created_at >= ?)
		  AND (? = '' OR created_at <= ?)
		  AND (? = '' OR action = ?)
		  AND (? = '' OR actor_user_id = CAST(? AS INTEGER))
		ORDER BY id DESC
		LIMIT ?
	`, teamID, from, from, to, to, action, action, actorUserID, actorUserID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]auditLogItem, 0)
	for rows.Next() {
		var id int64
		var teamIDV, actorUserIDV sql.NullInt64
		var actionV, targetType, targetID, metadataJSON, createdAt sql.NullString
		if err := rows.Scan(&id, &teamIDV, &actorUserIDV, &actionV, &targetType, &targetID, &metadataJSON, &createdAt); err != nil {
			return nil, err
		}
		var metadata any
		if metadataJSON.Valid && strings.TrimSpace(metadataJSON.String) != "" {
			_ = json.Unmarshal([]byte(metadataJSON.String), &metadata)
		}
		items = append(items, auditLogItem{
			ID:          id,
			TeamID:      nullInt64ToString(teamIDV),
			ActorUserID: nullInt64ToString(actorUserIDV),
			Action:      stringOrEmpty(actionV),
			TargetType:  stringOrEmpty(targetType),
			TargetID:    stringOrEmpty(targetID),
			Metadata:    metadata,
			CreatedAt:   stringOrEmpty(createdAt),
		})
	}
	return items, nil
}

func authenticateRequest(db *sql.DB, r *http.Request) (authContext, bool) {
	token := extractToken(r)
	if token == "" {
		return authContext{}, false
	}
	var auth authContext
	var expiresAt string
	err := queryRowDB(db, `
		SELECT s.user_id, u.email, s.expires_at
		FROM app_sessions s
		JOIN users u ON u.id = s.user_id
		WHERE s.token = ?
	`, token).Scan(&auth.UserID, &auth.Email, &expiresAt)
	if err != nil {
		return authContext{}, false
	}
	exp, err := time.Parse(time.RFC3339, expiresAt)
	if err != nil || time.Now().UTC().After(exp) {
		_, _ = execDB(db, `DELETE FROM app_sessions WHERE token = ?`, token)
		return authContext{}, false
	}
	return auth, true
}

func extractToken(r *http.Request) string {
	authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(authHeader), "bearer ") {
		return strings.TrimSpace(authHeader[7:])
	}
	return strings.TrimSpace(r.Header.Get("X-Session-Token"))
}

func requireTeamRole(db *sql.DB, r *http.Request, teamID int64, minRole string) (authContext, bool) {
	auth, ok := authenticateRequest(db, r)
	if !ok {
		return authContext{}, false
	}

	var role string
	err := queryRowDB(db, `SELECT role FROM team_members WHERE user_id = ? AND team_id = ?`, auth.UserID, teamID).Scan(&role)
	if err != nil {
		return authContext{}, false
	}
	if roleRank[role] < roleRank[minRole] {
		return authContext{}, false
	}
	return auth, true
}

func hashPassword(raw string) string {
	saltHex, _ := randomToken(16)
	salt, _ := hex.DecodeString(saltHex)
	if len(salt) == 0 {
		salt = []byte("fallback-salt")
	}
	iterations := 120000
	key := pbkdf2SHA256([]byte(raw), salt, iterations, 32)
	return fmt.Sprintf("pbkdf2$%d$%s$%s", iterations, hex.EncodeToString(salt), hex.EncodeToString(key))
}

func verifyPassword(stored string, raw string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) == 4 && parts[0] == "pbkdf2" {
		iterations, err := strconv.Atoi(parts[1])
		if err != nil || iterations <= 0 {
			return false
		}
		salt, err := hex.DecodeString(parts[2])
		if err != nil {
			return false
		}
		expected, err := hex.DecodeString(parts[3])
		if err != nil {
			return false
		}
		got := pbkdf2SHA256([]byte(raw), salt, iterations, len(expected))
		return subtle.ConstantTimeCompare(got, expected) == 1
	}
	// Legacy format backward compatibility.
	if len(parts) == 3 && parts[0] == "sha256" {
		sum := sha256.Sum256([]byte(parts[1] + ":" + raw))
		return hex.EncodeToString(sum[:]) == parts[2]
	}
	return false
}

func randomToken(numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func sessionExpiryTime() time.Time {
	days := 30
	if raw := strings.TrimSpace(os.Getenv("APP_SESSION_DAYS")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 && parsed <= 365 {
			days = parsed
		}
	}
	return time.Now().UTC().Add(time.Duration(days) * 24 * time.Hour)
}

func loginClientKey(r *http.Request) string {
	ip := strings.TrimSpace(r.Header.Get("X-Forwarded-For"))
	if ip == "" {
		ip = strings.TrimSpace(r.RemoteAddr)
	}
	if ip == "" {
		ip = "unknown"
	}
	return ip
}

func allowLoginAttempt(key string) (bool, int) {
	loginRateMu.Lock()
	defer loginRateMu.Unlock()
	now := time.Now()
	st := loginRate[key]
	if st == nil {
		st = &loginRateState{WindowStart: now}
		loginRate[key] = st
	}
	if !st.BlockedUntil.IsZero() && now.Before(st.BlockedUntil) {
		return false, int(st.BlockedUntil.Sub(now).Seconds()) + 1
	}
	if now.Sub(st.WindowStart) > 10*time.Minute {
		st.WindowStart = now
		st.Count = 0
		st.BlockedUntil = time.Time{}
	}
	return true, 0
}

func recordLoginFailure(key string) {
	loginRateMu.Lock()
	defer loginRateMu.Unlock()
	now := time.Now()
	st := loginRate[key]
	if st == nil {
		st = &loginRateState{WindowStart: now}
		loginRate[key] = st
	}
	if now.Sub(st.WindowStart) > 10*time.Minute {
		st.WindowStart = now
		st.Count = 0
		st.BlockedUntil = time.Time{}
	}
	st.Count++
	if st.Count >= 8 {
		st.BlockedUntil = now.Add(15 * time.Minute)
	}
}

func recordLoginSuccess(key string) {
	loginRateMu.Lock()
	defer loginRateMu.Unlock()
	delete(loginRate, key)
}

func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	hLen := 32
	numBlocks := (keyLen + hLen - 1) / hLen
	out := make([]byte, 0, numBlocks*hLen)
	for block := 1; block <= numBlocks; block++ {
		u := pbkdf2F(password, salt, iter, block)
		out = append(out, u...)
	}
	return out[:keyLen]
}

func pbkdf2F(password, salt []byte, iter, blockIndex int) []byte {
	mac := hmac.New(sha256.New, password)
	buf := make([]byte, len(salt)+4)
	copy(buf, salt)
	buf[len(salt)] = byte(blockIndex >> 24)
	buf[len(salt)+1] = byte(blockIndex >> 16)
	buf[len(salt)+2] = byte(blockIndex >> 8)
	buf[len(salt)+3] = byte(blockIndex)

	mac.Write(buf)
	u := mac.Sum(nil)
	t := make([]byte, len(u))
	copy(t, u)

	for i := 1; i < iter; i++ {
		mac = hmac.New(sha256.New, password)
		mac.Write(u)
		u = mac.Sum(nil)
		for j := range t {
			t[j] ^= u[j]
		}
	}
	return t
}

func teamRoutes(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/v1/teams/")
		parts := strings.Split(strings.Trim(path, "/"), "/")
		if len(parts) < 2 {
			http.NotFound(w, r)
			return
		}

		teamID, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil || teamID <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid team id"})
			return
		}

		switch {
		case len(parts) == 2 && parts[1] == "settings" && r.Method == http.MethodPatch:
			if _, ok := requireTeamRole(db, r, teamID, "manager"); !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			handlePatchTeamSettings(db, teamID, w, r)
		case len(parts) == 3 && parts[1] == "demos" && parts[2] == "scan" && r.Method == http.MethodPost:
			if _, ok := requireTeamRole(db, r, teamID, "coach"); !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			handleScanDemos(db, teamID, w)
		case len(parts) == 3 && parts[1] == "demos" && parts[2] == "detected" && r.Method == http.MethodGet:
			if _, ok := requireTeamRole(db, r, teamID, "viewer"); !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			handleListDetectedDemos(db, teamID, w)
		case len(parts) == 4 && parts[1] == "demos" && parts[3] == "ingest" && r.Method == http.MethodPost:
			if _, ok := requireTeamRole(db, r, teamID, "coach"); !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			sourceID, err := strconv.ParseInt(parts[2], 10, 64)
			if err != nil || sourceID <= 0 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid source id"})
				return
			}
			handleQueueIngest(db, teamID, sourceID, w, r)
		case len(parts) == 3 && parts[1] == "stats" && parts[2] == "players" && r.Method == http.MethodGet:
			if _, ok := requireTeamRole(db, r, teamID, "viewer"); !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			handleStatsPlayers(db, teamID, w, r)
		case len(parts) == 3 && parts[1] == "stats" && parts[2] == "team" && r.Method == http.MethodGet:
			if _, ok := requireTeamRole(db, r, teamID, "viewer"); !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			handleStatsTeam(db, teamID, w, r)
		case len(parts) == 3 && parts[1] == "stats" && parts[2] == "maps" && r.Method == http.MethodGet:
			if _, ok := requireTeamRole(db, r, teamID, "viewer"); !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			handleStatsMaps(db, teamID, w, r)
		case len(parts) == 2 && parts[1] == "sessions" && r.Method == http.MethodGet:
			if _, ok := requireTeamRole(db, r, teamID, "viewer"); !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			handleListSessions(db, teamID, w, r)
		case len(parts) == 2 && parts[1] == "sessions" && r.Method == http.MethodPost:
			if _, ok := requireTeamRole(db, r, teamID, "manager"); !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			handleCreateSession(db, teamID, w, r)
		case len(parts) == 3 && parts[1] == "sessions" && r.Method == http.MethodPatch:
			if _, ok := requireTeamRole(db, r, teamID, "manager"); !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			sessionID, err := strconv.ParseInt(parts[2], 10, 64)
			if err != nil || sessionID <= 0 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid session id"})
				return
			}
			handlePatchSession(db, teamID, sessionID, w, r)
		case len(parts) == 4 && parts[1] == "integrations" && parts[2] == "google" && parts[3] == "connect" && r.Method == http.MethodPost:
			if _, ok := requireTeamRole(db, r, teamID, "manager"); !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			handleGoogleConnect(db, teamID, w, r)
		case len(parts) == 4 && parts[1] == "integrations" && parts[2] == "google" && parts[3] == "sync" && r.Method == http.MethodPost:
			if _, ok := requireTeamRole(db, r, teamID, "manager"); !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			handleGoogleSync(db, teamID, w)
		case len(parts) == 2 && parts[1] == "jobs" && r.Method == http.MethodGet:
			if _, ok := requireTeamRole(db, r, teamID, "viewer"); !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			handleListJobs(db, teamID, w, r)
		case len(parts) == 2 && parts[1] == "members" && r.Method == http.MethodPost:
			auth, ok := requireTeamRole(db, r, teamID, "manager")
			if !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			handleCreateMember(db, auth, teamID, w, r)
		case len(parts) == 2 && parts[1] == "members" && r.Method == http.MethodGet:
			if _, ok := requireTeamRole(db, r, teamID, "viewer"); !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			handleListMembers(db, teamID, w)
		case len(parts) == 2 && parts[1] == "audit-logs" && r.Method == http.MethodGet:
			if _, ok := requireTeamRole(db, r, teamID, "manager"); !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			handleListAuditLogs(db, teamID, w, r)
		case len(parts) == 3 && parts[1] == "audit-logs" && parts[2] == "export" && r.Method == http.MethodGet:
			if _, ok := requireTeamRole(db, r, teamID, "manager"); !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			handleExportAuditLogsCSV(db, teamID, w, r)
		case len(parts) == 4 && parts[1] == "members" && parts[3] == "reset-password" && r.Method == http.MethodPost:
			auth, ok := requireTeamRole(db, r, teamID, "manager")
			if !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			targetUserID, err := strconv.ParseInt(parts[2], 10, 64)
			if err != nil || targetUserID <= 0 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid user id"})
				return
			}
			handleResetMemberPassword(db, auth, teamID, targetUserID, w, r)
		case len(parts) == 3 && parts[1] == "jobs" && parts[2] == "summary" && r.Method == http.MethodGet:
			if _, ok := requireTeamRole(db, r, teamID, "viewer"); !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			handleJobsSummary(db, teamID, w)
		case len(parts) == 4 && parts[1] == "jobs" && parts[2] == "summary" && parts[3] == "snapshot" && r.Method == http.MethodPost:
			if _, ok := requireTeamRole(db, r, teamID, "manager"); !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			handleCreateJobsSummarySnapshot(db, teamID, w, r)
		case len(parts) == 4 && parts[1] == "jobs" && parts[2] == "summary" && parts[3] == "history" && r.Method == http.MethodGet:
			if _, ok := requireTeamRole(db, r, teamID, "viewer"); !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			handleJobsSummaryHistory(db, teamID, w, r)
		case len(parts) == 4 && parts[1] == "jobs" && parts[3] == "retry" && r.Method == http.MethodPost:
			if _, ok := requireTeamRole(db, r, teamID, "manager"); !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			jobID, err := strconv.ParseInt(parts[2], 10, 64)
			if err != nil || jobID <= 0 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid job id"})
				return
			}
			handleRetryJob(db, teamID, jobID, w, r)
		case len(parts) == 4 && parts[1] == "jobs" && parts[3] == "cancel" && r.Method == http.MethodPost:
			if _, ok := requireTeamRole(db, r, teamID, "manager"); !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			jobID, err := strconv.ParseInt(parts[2], 10, 64)
			if err != nil || jobID <= 0 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid job id"})
				return
			}
			handleCancelJob(db, teamID, jobID, w, r)
		default:
			http.NotFound(w, r)
		}
	}
}

type statsFilters struct {
	From      string
	To        string
	Map       string
	Kind      string
	Side      string
	Player    string
	SessionID string
}

func parseStatsFilters(r *http.Request) statsFilters {
	q := r.URL.Query()
	return statsFilters{
		From:      strings.TrimSpace(q.Get("from")),
		To:        strings.TrimSpace(q.Get("to")),
		Map:       strings.TrimSpace(q.Get("map")),
		Kind:      strings.TrimSpace(q.Get("kind")),
		Side:      strings.TrimSpace(q.Get("side")),
		Player:    strings.TrimSpace(q.Get("player")),
		SessionID: strings.TrimSpace(q.Get("session_id")),
	}
}

type patchSettingsInput struct {
	DemosPath string `json:"demos_path"`
	Timezone  string `json:"timezone"`
}

type sessionInput struct {
	Kind      string `json:"kind"`
	Title     string `json:"title"`
	StartsAt  string `json:"starts_at"`
	EndsAt    string `json:"ends_at"`
	Opponent  string `json:"opponent"`
	EventName string `json:"event_name"`
	MapPool   string `json:"map_pool"`
	Notes     string `json:"notes"`
	YouTube   string `json:"youtube_url"`
}

type googleConnectInput struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresAt    string `json:"expires_at"`
}

type queueIngestInput struct {
	SessionID int64  `json:"session_id"`
	MatchType string `json:"match_type"`
}

type loginInput struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type changePasswordInput struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

type authContext struct {
	UserID int64
	Email  string
}

type createMemberInput struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	FullName string `json:"full_name"`
	Role     string `json:"role"`
}

func handlePatchTeamSettings(db *sql.DB, teamID int64, w http.ResponseWriter, r *http.Request) {
	var in patchSettingsInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}
	if in.Timezone == "" {
		in.Timezone = "America/Sao_Paulo"
	}

	_, err := execDB(db, `
		INSERT INTO team_settings(team_id, demos_path, timezone, updated_at)
		VALUES(?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(team_id) DO UPDATE SET
			demos_path=excluded.demos_path,
			timezone=excluded.timezone,
			updated_at=CURRENT_TIMESTAMP
	`, teamID, strings.TrimSpace(in.DemosPath), strings.TrimSpace(in.Timezone))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"team_id":    teamID,
		"demos_path": in.DemosPath,
		"timezone":   in.Timezone,
	})
}

func handleScanDemos(db *sql.DB, teamID int64, w http.ResponseWriter) {
	var demosPath string
	if err := queryRowDB(db, `SELECT demos_path FROM team_settings WHERE team_id = ?`, teamID).Scan(&demosPath); err != nil {
		if err == sql.ErrNoRows {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "team demos_path not configured"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if demosPath == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "team demos_path is empty"})
		return
	}

	knownHashes, err := loadKnownMatchHashes(db)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	detected := 0
	ignored := 0
	err = filepath.WalkDir(demosPath, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if !strings.EqualFold(filepath.Ext(d.Name()), ".dem") {
			return nil
		}

		hash, err := fileSHA256(path)
		if err != nil {
			return err
		}
		status := "detected"
		if knownHashes[hash] {
			status = "ignored_duplicate"
		}
		if err := upsertDemoSource(db, teamID, path, hash, status); err != nil {
			return err
		}
		if status == "detected" {
			detected++
		} else {
			ignored++
		}
		return nil
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"team_id":  teamID,
		"detected": detected,
		"ignored":  ignored,
	})
}

func handleListDetectedDemos(db *sql.DB, teamID int64, w http.ResponseWriter) {
	rows, err := queryDB(db, `
		SELECT id, file_path, file_hash, status, detected_at
		FROM demo_sources
		WHERE team_id = ? AND status = 'detected'
		ORDER BY detected_at DESC
	`, teamID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()

	items := make([]map[string]any, 0)
	for rows.Next() {
		var id int64
		var filePath, fileHash, status, detectedAt string
		if err := rows.Scan(&id, &filePath, &fileHash, &status, &detectedAt); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		items = append(items, map[string]any{
			"id":          id,
			"file_path":   filePath,
			"file_hash":   fileHash,
			"status":      status,
			"detected_at": detectedAt,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"team_id": teamID,
		"items":   items,
	})
}

func handleQueueIngest(db *sql.DB, teamID int64, sourceID int64, w http.ResponseWriter, r *http.Request) {
	var in queueIngestInput
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&in)
	}
	in.MatchType = strings.TrimSpace(in.MatchType)
	if in.MatchType != "" && in.MatchType != "practice" && in.MatchType != "official" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "match_type must be practice or official"})
		return
	}

	tx, err := db.Begin()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer tx.Rollback()

	var currentStatus string
	err = queryRowTx(tx, `SELECT status FROM demo_sources WHERE id = ? AND team_id = ?`, sourceID, teamID).Scan(&currentStatus)
	if err != nil {
		if err == sql.ErrNoRows {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "demo source not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if currentStatus != "detected" && currentStatus != "failed" {
		writeJSON(w, http.StatusConflict, map[string]string{"error": fmt.Sprintf("cannot queue demo with status=%s", currentStatus)})
		return
	}

	if in.SessionID > 0 {
		var exists int
		if err := queryRowTx(tx, `SELECT COUNT(1) FROM sessions WHERE id = ? AND team_id = ?`, in.SessionID, teamID).Scan(&exists); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if exists == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "session_id not found for team"})
			return
		}
	}

	if _, err := execTx(tx, `UPDATE demo_sources SET status='queued', error_msg=NULL WHERE id = ?`, sourceID); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	payload := fmt.Sprintf(`{"demo_source_id":%d,"session_id":%d,"match_type":%q}`, sourceID, in.SessionID, in.MatchType)
	jobID, err := insertIDTx(tx, `
		INSERT INTO jobs(team_id, type, payload_json, status, run_after)
		VALUES(?, 'ingest_demo', ?, 'pending', CURRENT_TIMESTAMP)
	`, teamID, payload)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if err := tx.Commit(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if auth, ok := authenticateRequest(db, r); ok {
		_ = recordAudit(db, int64Ptr(teamID), int64Ptr(auth.UserID), "demo.ingest_queued", "demo_source", strconv.FormatInt(sourceID, 10), map[string]any{
			"job_id":     jobID,
			"session_id": in.SessionID,
			"match_type": in.MatchType,
		})
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"job_id":         jobID,
		"demo_source_id": sourceID,
		"status":         "queued",
		"session_id":     in.SessionID,
		"match_type":     in.MatchType,
	})
}

func handleStatsPlayers(db *sql.DB, teamID int64, w http.ResponseWriter, r *http.Request) {
	f := parseStatsFilters(r)
	rows, err := queryDB(db, `
		SELECT
			p.steam_id64,
			p.name,
			COUNT(DISTINCT s.match_id) AS matches,
			AVG(s.kills) AS avg_kills,
			AVG(s.deaths) AS avg_deaths,
			AVG(s.assists) AS avg_assists,
			AVG(s.kdr) AS avg_kdr,
			AVG(s.kpr) AS avg_kpr,
			AVG(s.dpr) AS avg_dpr,
			AVG(s.adr) AS avg_adr,
			AVG(s.kast) AS avg_kast,
			AVG(s.impact) AS avg_impact
		FROM player_match_stats s
		JOIN players p ON p.steam_id64 = s.steam_id64
		JOIN matches m ON m.id = s.match_id
		WHERE (m.team_id = ? OR m.team_id IS NULL)
		  AND (? = '' OR m.demo_date >= ?)
		  AND (? = '' OR m.demo_date <= ?)
		  AND (? = '' OR LOWER(m.map_name) = LOWER(?))
		  AND (? = '' OR LOWER(COALESCE(m.match_type, '')) = LOWER(?))
		  AND (? = '' OR UPPER(COALESCE(s.started_side, '')) = UPPER(?))
		  AND (? = '' OR LOWER(p.name) LIKE '%' || LOWER(?) || '%')
		  AND (? = '' OR m.session_id = CAST(? AS INTEGER))
		GROUP BY p.steam_id64, p.name
		ORDER BY matches DESC, avg_kills DESC
		LIMIT 200
	`, teamID, f.From, f.From, f.To, f.To, f.Map, f.Map, f.Kind, f.Kind, f.Side, f.Side, f.Player, f.Player, f.SessionID, f.SessionID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()

	items := make([]map[string]any, 0)
	for rows.Next() {
		var steamID, name string
		var matches int
		var avgKills, avgDeaths, avgAssists, avgKDR, avgKPR, avgDPR, avgADR, avgKAST, avgImpact sql.NullFloat64
		if err := rows.Scan(&steamID, &name, &matches, &avgKills, &avgDeaths, &avgAssists, &avgKDR, &avgKPR, &avgDPR, &avgADR, &avgKAST, &avgImpact); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		items = append(items, map[string]any{
			"steam_id64":  steamID,
			"name":        name,
			"matches":     matches,
			"avg_kills":   floatOrZero(avgKills),
			"avg_deaths":  floatOrZero(avgDeaths),
			"avg_assists": floatOrZero(avgAssists),
			"avg_kdr":     floatOrZero(avgKDR),
			"avg_kpr":     floatOrZero(avgKPR),
			"avg_dpr":     floatOrZero(avgDPR),
			"avg_adr":     floatOrZero(avgADR),
			"avg_kast":    floatOrZero(avgKAST),
			"avg_impact":  floatOrZero(avgImpact),
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"team_id": teamID,
		"filters": f,
		"items":   items,
	})
}

func handleStatsTeam(db *sql.DB, teamID int64, w http.ResponseWriter, r *http.Request) {
	f := parseStatsFilters(r)
	var matches, players int
	var avgKills, avgDeaths, avgAssists, avgKDR, avgKPR, avgDPR, avgADR, avgKAST, avgImpact sql.NullFloat64
	err := queryRowDB(db, `
		SELECT
			COUNT(DISTINCT s.match_id) AS matches,
			COUNT(DISTINCT s.steam_id64) AS players,
			AVG(s.kills) AS avg_kills,
			AVG(s.deaths) AS avg_deaths,
			AVG(s.assists) AS avg_assists,
			AVG(s.kdr) AS avg_kdr,
			AVG(s.kpr) AS avg_kpr,
			AVG(s.dpr) AS avg_dpr,
			AVG(s.adr) AS avg_adr,
			AVG(s.kast) AS avg_kast,
			AVG(s.impact) AS avg_impact
		FROM player_match_stats s
		JOIN matches m ON m.id = s.match_id
		WHERE (m.team_id = ? OR m.team_id IS NULL)
		  AND (? = '' OR m.demo_date >= ?)
		  AND (? = '' OR m.demo_date <= ?)
		  AND (? = '' OR LOWER(m.map_name) = LOWER(?))
		  AND (? = '' OR LOWER(COALESCE(m.match_type, '')) = LOWER(?))
		  AND (? = '' OR UPPER(COALESCE(s.started_side, '')) = UPPER(?))
		  AND (? = '' OR m.session_id = CAST(? AS INTEGER))
	`, teamID, f.From, f.From, f.To, f.To, f.Map, f.Map, f.Kind, f.Kind, f.Side, f.Side, f.SessionID, f.SessionID).Scan(
		&matches, &players, &avgKills, &avgDeaths, &avgAssists, &avgKDR, &avgKPR, &avgDPR, &avgADR, &avgKAST, &avgImpact,
	)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"team_id": teamID,
		"filters": f,
		"summary": map[string]any{
			"matches":     matches,
			"players":     players,
			"avg_kills":   floatOrZero(avgKills),
			"avg_deaths":  floatOrZero(avgDeaths),
			"avg_assists": floatOrZero(avgAssists),
			"avg_kdr":     floatOrZero(avgKDR),
			"avg_kpr":     floatOrZero(avgKPR),
			"avg_dpr":     floatOrZero(avgDPR),
			"avg_adr":     floatOrZero(avgADR),
			"avg_kast":    floatOrZero(avgKAST),
			"avg_impact":  floatOrZero(avgImpact),
		},
	})
}

func handleStatsMaps(db *sql.DB, teamID int64, w http.ResponseWriter, r *http.Request) {
	f := parseStatsFilters(r)
	rows, err := queryDB(db, `
		SELECT
			m.map_name,
			COUNT(DISTINCT s.match_id) AS matches,
			AVG(s.kills) AS avg_kills,
			AVG(s.deaths) AS avg_deaths,
			AVG(s.kdr) AS avg_kdr,
			AVG(s.adr) AS avg_adr,
			AVG(s.kast) AS avg_kast,
			AVG(s.impact) AS avg_impact
		FROM player_match_stats s
		JOIN matches m ON m.id = s.match_id
		WHERE (m.team_id = ? OR m.team_id IS NULL)
		  AND (? = '' OR m.demo_date >= ?)
		  AND (? = '' OR m.demo_date <= ?)
		  AND (? = '' OR LOWER(m.map_name) = LOWER(?))
		  AND (? = '' OR LOWER(COALESCE(m.match_type, '')) = LOWER(?))
		  AND (? = '' OR UPPER(COALESCE(s.started_side, '')) = UPPER(?))
		  AND (? = '' OR m.session_id = CAST(? AS INTEGER))
		GROUP BY m.map_name
		ORDER BY matches DESC, m.map_name
	`, teamID, f.From, f.From, f.To, f.To, f.Map, f.Map, f.Kind, f.Kind, f.Side, f.Side, f.SessionID, f.SessionID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()

	items := make([]map[string]any, 0)
	for rows.Next() {
		var mapName string
		var matches int
		var avgKills, avgDeaths, avgKDR, avgADR, avgKAST, avgImpact sql.NullFloat64
		if err := rows.Scan(&mapName, &matches, &avgKills, &avgDeaths, &avgKDR, &avgADR, &avgKAST, &avgImpact); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		items = append(items, map[string]any{
			"map_name":   mapName,
			"matches":    matches,
			"avg_kills":  floatOrZero(avgKills),
			"avg_deaths": floatOrZero(avgDeaths),
			"avg_kdr":    floatOrZero(avgKDR),
			"avg_adr":    floatOrZero(avgADR),
			"avg_kast":   floatOrZero(avgKAST),
			"avg_impact": floatOrZero(avgImpact),
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"team_id": teamID,
		"filters": f,
		"items":   items,
	})
}

func handleListSessions(db *sql.DB, teamID int64, w http.ResponseWriter, r *http.Request) {
	f := parseStatsFilters(r)
	rows, err := queryDB(db, `
		SELECT id, kind, title, starts_at, ends_at, opponent, event_name, map_pool, notes, youtube_url, created_at, updated_at
		FROM sessions
		WHERE team_id = ?
		  AND (? = '' OR starts_at >= ?)
		  AND (? = '' OR starts_at <= ?)
		  AND (? = '' OR kind = ?)
		ORDER BY starts_at DESC, id DESC
	`, teamID, f.From, f.From, f.To, f.To, f.Kind, f.Kind)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()

	items := make([]map[string]any, 0)
	for rows.Next() {
		var id int64
		var kind, title, startsAt, endsAt, createdAt, updatedAt string
		var opponent, eventName, mapPool, notes, youtube sql.NullString
		if err := rows.Scan(&id, &kind, &title, &startsAt, &endsAt, &opponent, &eventName, &mapPool, &notes, &youtube, &createdAt, &updatedAt); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		items = append(items, map[string]any{
			"id":          id,
			"kind":        kind,
			"title":       title,
			"starts_at":   startsAt,
			"ends_at":     endsAt,
			"opponent":    stringOrEmpty(opponent),
			"event_name":  stringOrEmpty(eventName),
			"map_pool":    stringOrEmpty(mapPool),
			"notes":       stringOrEmpty(notes),
			"youtube_url": stringOrEmpty(youtube),
			"created_at":  createdAt,
			"updated_at":  updatedAt,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"team_id": teamID,
		"filters": map[string]string{
			"from": f.From,
			"to":   f.To,
			"kind": f.Kind,
		},
		"items": items,
	})
}

func handleCreateSession(db *sql.DB, teamID int64, w http.ResponseWriter, r *http.Request) {
	var in sessionInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}
	if in.Kind != "practice" && in.Kind != "official" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "kind must be practice or official"})
		return
	}
	if strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.StartsAt) == "" || strings.TrimSpace(in.EndsAt) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "title, starts_at and ends_at are required"})
		return
	}

	id, err := insertIDDB(db, `
		INSERT INTO sessions(team_id, kind, title, starts_at, ends_at, opponent, event_name, map_pool, notes, youtube_url)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, teamID, in.Kind, strings.TrimSpace(in.Title), strings.TrimSpace(in.StartsAt), strings.TrimSpace(in.EndsAt),
		strings.TrimSpace(in.Opponent), strings.TrimSpace(in.EventName), strings.TrimSpace(in.MapPool),
		strings.TrimSpace(in.Notes), strings.TrimSpace(in.YouTube))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if auth, ok := authenticateRequest(db, r); ok {
		_ = recordAudit(db, int64Ptr(teamID), int64Ptr(auth.UserID), "session.create", "session", strconv.FormatInt(id, 10), map[string]any{
			"kind":  in.Kind,
			"title": in.Title,
		})
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"id":      id,
		"team_id": teamID,
		"kind":    in.Kind,
		"title":   in.Title,
	})
}

func handlePatchSession(db *sql.DB, teamID int64, sessionID int64, w http.ResponseWriter, r *http.Request) {
	var in sessionInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}
	if in.Kind != "" && in.Kind != "practice" && in.Kind != "official" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "kind must be practice or official"})
		return
	}

	res, err := execDB(db, `
		UPDATE sessions
		SET kind = COALESCE(NULLIF(?, ''), kind),
		    title = COALESCE(NULLIF(?, ''), title),
		    starts_at = COALESCE(NULLIF(?, ''), starts_at),
		    ends_at = COALESCE(NULLIF(?, ''), ends_at),
		    opponent = COALESCE(NULLIF(?, ''), opponent),
		    event_name = COALESCE(NULLIF(?, ''), event_name),
		    map_pool = COALESCE(NULLIF(?, ''), map_pool),
		    notes = COALESCE(NULLIF(?, ''), notes),
		    youtube_url = COALESCE(NULLIF(?, ''), youtube_url),
		    updated_at = CURRENT_TIMESTAMP
		WHERE id = ? AND team_id = ?
	`, strings.TrimSpace(in.Kind), strings.TrimSpace(in.Title), strings.TrimSpace(in.StartsAt), strings.TrimSpace(in.EndsAt),
		strings.TrimSpace(in.Opponent), strings.TrimSpace(in.EventName), strings.TrimSpace(in.MapPool),
		strings.TrimSpace(in.Notes), strings.TrimSpace(in.YouTube), sessionID, teamID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
		return
	}
	if auth, ok := authenticateRequest(db, r); ok {
		_ = recordAudit(db, int64Ptr(teamID), int64Ptr(auth.UserID), "session.update", "session", strconv.FormatInt(sessionID, 10), map[string]any{
			"kind":  in.Kind,
			"title": in.Title,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"id":      sessionID,
		"team_id": teamID,
		"status":  "updated",
	})
}

func handleGoogleConnect(db *sql.DB, teamID int64, w http.ResponseWriter, r *http.Request) {
	var in googleConnectInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}
	if strings.TrimSpace(in.AccessToken) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "access_token is required"})
		return
	}

	_, err := execDB(db, `
		INSERT INTO oauth_connections(team_id, provider, access_token_enc, refresh_token_enc, expires_at, updated_at)
		VALUES(?, 'google_calendar', ?, ?, NULLIF(?, ''), CURRENT_TIMESTAMP)
		ON CONFLICT(team_id, provider) DO UPDATE SET
			access_token_enc = excluded.access_token_enc,
			refresh_token_enc = excluded.refresh_token_enc,
			expires_at = excluded.expires_at,
			updated_at = CURRENT_TIMESTAMP
	`, teamID, strings.TrimSpace(in.AccessToken), strings.TrimSpace(in.RefreshToken), strings.TrimSpace(in.ExpiresAt))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"team_id":  teamID,
		"provider": "google_calendar",
		"status":   "connected",
	})
}

func handleGoogleSync(db *sql.DB, teamID int64, w http.ResponseWriter) {
	jobID, err := insertIDDB(db, `
		INSERT INTO jobs(team_id, type, payload_json, status, run_after)
		VALUES(?, 'sync_google_calendar', '{}', 'pending', CURRENT_TIMESTAMP)
	`, teamID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"job_id":   jobID,
		"team_id":  teamID,
		"status":   "queued",
		"job_type": "sync_google_calendar",
	})
}

func handleListJobs(db *sql.DB, teamID int64, w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	jobType := strings.TrimSpace(q.Get("type"))
	status := strings.TrimSpace(q.Get("status"))
	limit := 50
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		if parsed, err := strconv.Atoi(rawLimit); err == nil && parsed > 0 && parsed <= 500 {
			limit = parsed
		}
	}

	rows, err := queryDB(db, `
		SELECT id, type, status, attempts, cancel_requested, run_after, started_at, finished_at, error_msg, created_at
		FROM jobs
		WHERE team_id = ?
		  AND (? = '' OR type = ?)
		  AND (? = '' OR status = ?)
		ORDER BY id DESC
		LIMIT ?
	`, teamID, jobType, jobType, status, status, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()

	items := make([]map[string]any, 0)
	for rows.Next() {
		var id int64
		var t, s, createdAt string
		var attempts, cancelRequested int
		var runAfter, startedAt, finishedAt, errorMsg sql.NullString
		if err := rows.Scan(&id, &t, &s, &attempts, &cancelRequested, &runAfter, &startedAt, &finishedAt, &errorMsg, &createdAt); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		items = append(items, map[string]any{
			"id":               id,
			"type":             t,
			"status":           s,
			"attempts":         attempts,
			"cancel_requested": cancelRequested == 1,
			"run_after":        stringOrEmpty(runAfter),
			"started_at":       stringOrEmpty(startedAt),
			"finished_at":      stringOrEmpty(finishedAt),
			"error_msg":        stringOrEmpty(errorMsg),
			"created_at":       createdAt,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"team_id": teamID,
		"filters": map[string]any{
			"type":   jobType,
			"status": status,
			"limit":  limit,
		},
		"items": items,
	})
}

func handleJobsSummary(db *sql.DB, teamID int64, w http.ResponseWriter) {
	var total, pending, running, done, failed, canceled, retrying int
	err := queryRowDB(db, `
		SELECT
			COUNT(1) AS total,
			SUM(CASE WHEN status = 'pending' THEN 1 ELSE 0 END) AS pending,
			SUM(CASE WHEN status = 'running' THEN 1 ELSE 0 END) AS running,
			SUM(CASE WHEN status = 'done' THEN 1 ELSE 0 END) AS done,
			SUM(CASE WHEN status = 'failed' THEN 1 ELSE 0 END) AS failed,
			SUM(CASE WHEN cancel_requested = 1 THEN 1 ELSE 0 END) AS canceled,
			SUM(CASE WHEN status = 'pending' AND attempts > 0 THEN 1 ELSE 0 END) AS retrying
		FROM jobs
		WHERE team_id = ?
	`, teamID).Scan(&total, &pending, &running, &done, &failed, &canceled, &retrying)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	rows, err := queryDB(db, `
		SELECT
			type,
			COUNT(1) AS total,
			SUM(CASE WHEN status = 'pending' THEN 1 ELSE 0 END) AS pending,
			SUM(CASE WHEN status = 'running' THEN 1 ELSE 0 END) AS running,
			SUM(CASE WHEN status = 'done' THEN 1 ELSE 0 END) AS done,
			SUM(CASE WHEN status = 'failed' THEN 1 ELSE 0 END) AS failed
		FROM jobs
		WHERE team_id = ?
		GROUP BY type
		ORDER BY type
	`, teamID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()

	byType := make([]map[string]any, 0)
	for rows.Next() {
		var t string
		var tTotal, tPending, tRunning, tDone, tFailed int
		if err := rows.Scan(&t, &tTotal, &tPending, &tRunning, &tDone, &tFailed); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		byType = append(byType, map[string]any{
			"type":    t,
			"total":   tTotal,
			"pending": tPending,
			"running": tRunning,
			"done":    tDone,
			"failed":  tFailed,
		})
	}

	failureRate := 0.0
	if total > 0 {
		failureRate = (float64(failed) / float64(total)) * 100.0
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"team_id": teamID,
		"summary": map[string]any{
			"total":        total,
			"pending":      pending,
			"running":      running,
			"done":         done,
			"failed":       failed,
			"canceled":     canceled,
			"retrying":     retrying,
			"failure_rate": failureRate,
		},
		"by_type": byType,
	})
}

func handleCreateJobsSummarySnapshot(db *sql.DB, teamID int64, w http.ResponseWriter, r *http.Request) {
	var total, pending, running, done, failed, canceled, retrying int
	err := queryRowDB(db, `
		SELECT
			COUNT(1) AS total,
			SUM(CASE WHEN status = 'pending' THEN 1 ELSE 0 END) AS pending,
			SUM(CASE WHEN status = 'running' THEN 1 ELSE 0 END) AS running,
			SUM(CASE WHEN status = 'done' THEN 1 ELSE 0 END) AS done,
			SUM(CASE WHEN status = 'failed' THEN 1 ELSE 0 END) AS failed,
			SUM(CASE WHEN cancel_requested = 1 THEN 1 ELSE 0 END) AS canceled,
			SUM(CASE WHEN status = 'pending' AND attempts > 0 THEN 1 ELSE 0 END) AS retrying
		FROM jobs
		WHERE team_id = ?
	`, teamID).Scan(&total, &pending, &running, &done, &failed, &canceled, &retrying)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	failureRate := 0.0
	if total > 0 {
		failureRate = (float64(failed) / float64(total)) * 100.0
	}

	today := time.Now().UTC().Format("2006-01-02")
	_, err = execDB(db, `
		INSERT INTO job_summary_snapshots(team_id, snapshot_date, total, pending, running, done, failed, canceled, retrying, failure_rate)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(team_id, snapshot_date) DO UPDATE SET
			total=excluded.total,
			pending=excluded.pending,
			running=excluded.running,
			done=excluded.done,
			failed=excluded.failed,
			canceled=excluded.canceled,
			retrying=excluded.retrying,
			failure_rate=excluded.failure_rate,
			created_at=CURRENT_TIMESTAMP
	`, teamID, today, total, pending, running, done, failed, canceled, retrying, failureRate)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if auth, ok := authenticateRequest(db, r); ok {
		_ = recordAudit(db, int64Ptr(teamID), int64Ptr(auth.UserID), "jobs.snapshot_create", "team", strconv.FormatInt(teamID, 10), map[string]any{
			"total":    total,
			"failed":   failed,
			"retrying": retrying,
		})
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"team_id":       teamID,
		"snapshot_date": "today",
		"summary": map[string]any{
			"total":        total,
			"pending":      pending,
			"running":      running,
			"done":         done,
			"failed":       failed,
			"canceled":     canceled,
			"retrying":     retrying,
			"failure_rate": failureRate,
		},
	})
}

func handleJobsSummaryHistory(db *sql.DB, teamID int64, w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from := strings.TrimSpace(q.Get("from"))
	to := strings.TrimSpace(q.Get("to"))
	limit := 60
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		if parsed, err := strconv.Atoi(rawLimit); err == nil && parsed > 0 && parsed <= 365 {
			limit = parsed
		}
	}

	rows, err := queryDB(db, `
		SELECT snapshot_date, total, pending, running, done, failed, canceled, retrying, failure_rate, created_at
		FROM job_summary_snapshots
		WHERE team_id = ?
		  AND (? = '' OR snapshot_date >= ?)
		  AND (? = '' OR snapshot_date <= ?)
		ORDER BY snapshot_date DESC
		LIMIT ?
	`, teamID, from, from, to, to, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()

	items := make([]map[string]any, 0)
	for rows.Next() {
		var date, createdAt string
		var total, pending, running, done, failed, canceled, retrying int
		var failureRate float64
		if err := rows.Scan(&date, &total, &pending, &running, &done, &failed, &canceled, &retrying, &failureRate, &createdAt); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		items = append(items, map[string]any{
			"snapshot_date": date,
			"total":         total,
			"pending":       pending,
			"running":       running,
			"done":          done,
			"failed":        failed,
			"canceled":      canceled,
			"retrying":      retrying,
			"failure_rate":  failureRate,
			"created_at":    createdAt,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"team_id": teamID,
		"filters": map[string]any{
			"from":  from,
			"to":    to,
			"limit": limit,
		},
		"items": items,
	})
}

func handleRetryJob(db *sql.DB, teamID int64, jobID int64, w http.ResponseWriter, r *http.Request) {
	tx, err := db.Begin()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer tx.Rollback()

	var jobType, status string
	var attempts int
	err = queryRowTx(tx, `
		SELECT type, status, attempts
		FROM jobs
		WHERE id = ? AND team_id = ?
	`, jobID, teamID).Scan(&jobType, &status, &attempts)
	if err != nil {
		if err == sql.ErrNoRows {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	if status != "failed" && status != "done" {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "only failed or done jobs can be retried manually"})
		return
	}
	if jobType != "ingest_demo" && jobType != "sync_google_calendar" && jobType != "snapshot_jobs_summary" {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "job type not retryable"})
		return
	}

	_, err = execTx(tx, `
		UPDATE jobs
		SET status = 'pending',
		    attempts = 0,
		    run_after = CURRENT_TIMESTAMP,
		    started_at = NULL,
		    finished_at = NULL,
		    error_msg = NULL
		WHERE id = ? AND team_id = ?
	`, jobID, teamID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	if err := tx.Commit(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"job_id":       jobID,
		"team_id":      teamID,
		"previous":     status,
		"job_type":     jobType,
		"old_attempts": attempts,
		"status":       "pending",
	})
	if auth, ok := authenticateRequest(db, r); ok {
		_ = recordAudit(db, int64Ptr(teamID), int64Ptr(auth.UserID), "job.retry", "job", strconv.FormatInt(jobID, 10), map[string]any{
			"job_type":     jobType,
			"old_attempts": attempts,
		})
	}
}

func handleCancelJob(db *sql.DB, teamID int64, jobID int64, w http.ResponseWriter, r *http.Request) {
	tx, err := db.Begin()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer tx.Rollback()

	var status string
	err = queryRowTx(tx, `SELECT status FROM jobs WHERE id = ? AND team_id = ?`, jobID, teamID).Scan(&status)
	if err != nil {
		if err == sql.ErrNoRows {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	switch status {
	case "pending":
		_, err = execTx(tx, `
			UPDATE jobs
			SET status = 'failed',
			    cancel_requested = 1,
			    finished_at = CURRENT_TIMESTAMP,
			    error_msg = 'canceled by user'
			WHERE id = ? AND team_id = ?
		`, jobID, teamID)
	case "running":
		_, err = execTx(tx, `
			UPDATE jobs
			SET cancel_requested = 1,
			    error_msg = 'cancel requested by user'
			WHERE id = ? AND team_id = ?
		`, jobID, teamID)
	default:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "only pending or running jobs can be canceled"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if err := tx.Commit(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	resultStatus := "failed"
	if status == "running" {
		resultStatus = "running"
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"job_id":           jobID,
		"team_id":          teamID,
		"previous_status":  status,
		"cancel_requested": true,
		"status":           resultStatus,
	})
	if auth, ok := authenticateRequest(db, r); ok {
		_ = recordAudit(db, int64Ptr(teamID), int64Ptr(auth.UserID), "job.cancel", "job", strconv.FormatInt(jobID, 10), map[string]any{
			"previous_status": status,
		})
	}
}

func loadKnownMatchHashes(db *sql.DB) (map[string]bool, error) {
	rows, err := queryDB(db, `SELECT demo_hash FROM matches WHERE demo_hash IS NOT NULL AND demo_hash <> ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]bool)
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			return nil, err
		}
		out[hash] = true
	}
	return out, nil
}

func upsertDemoSource(db *sql.DB, teamID int64, path string, hash string, status string) error {
	var prev string
	err := queryRowDB(db, `SELECT status FROM demo_sources WHERE team_id = ? AND file_path = ?`, teamID, path).Scan(&prev)
	if err != nil && err != sql.ErrNoRows {
		return err
	}

	if err == sql.ErrNoRows {
		_, err = execDB(db, `
			INSERT INTO demo_sources(team_id, file_path, file_hash, status)
			VALUES(?, ?, ?, ?)
		`, teamID, path, hash, status)
		return err
	}

	nextStatus := prev
	if prev == "detected" || prev == "failed" || prev == "ignored_duplicate" {
		nextStatus = status
	}
	_, err = execDB(db, `
		UPDATE demo_sources
		SET file_hash = ?, status = ?, detected_at = CURRENT_TIMESTAMP
		WHERE team_id = ? AND file_path = ?
	`, hash, nextStatus, teamID, path)
	return err
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func bootstrapDefaultTeam(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var orgID int64
	err = queryRowTx(tx, `SELECT id FROM organizations ORDER BY id LIMIT 1`).Scan(&orgID)
	if err == sql.ErrNoRows {
		orgID, err = insertIDTx(tx, `INSERT INTO organizations(name) VALUES('Default Org')`)
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	}

	var teamID int64
	err = queryRowTx(tx, `SELECT id FROM app_teams ORDER BY id LIMIT 1`).Scan(&teamID)
	if err == sql.ErrNoRows {
		teamID, err = insertIDTx(tx, `INSERT INTO app_teams(organization_id, name, slug) VALUES(?, 'Default Team', 'default-team')`, orgID)
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	}

	if _, err := execTx(tx, `
		INSERT INTO team_settings(team_id, timezone)
		VALUES(?, 'America/Sao_Paulo')
		ON CONFLICT(team_id) DO NOTHING
	`, teamID); err != nil {
		return err
	}

	defaultEmail := strings.ToLower(strings.TrimSpace(envOrDefault("APP_DEFAULT_EMAIL", "admin@local")))
	defaultPassword := envOrDefault("APP_DEFAULT_PASSWORD", "admin123")
	var userID int64
	err = queryRowTx(tx, `SELECT id FROM users WHERE LOWER(email) = LOWER(?)`, defaultEmail).Scan(&userID)
	if err == sql.ErrNoRows {
		userID, err = insertIDTx(tx, `INSERT INTO users(email, password_hash, full_name) VALUES(?, ?, 'Default Admin')`, defaultEmail, hashPassword(defaultPassword))
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	}

	if _, err := execTx(tx, `
		INSERT INTO team_members(team_id, user_id, role)
		VALUES(?, ?, 'owner')
		ON CONFLICT(team_id, user_id) DO UPDATE SET role = 'owner'
	`, teamID, userID); err != nil {
		return err
	}

	return tx.Commit()
}

func recordAudit(db *sql.DB, teamID *int64, actorUserID *int64, action string, targetType string, targetID string, metadata map[string]any) error {
	var metadataJSON string
	if metadata != nil {
		b, err := json.Marshal(metadata)
		if err != nil {
			return err
		}
		metadataJSON = string(b)
	}

	var teamArg any = nil
	if teamID != nil {
		teamArg = *teamID
	}
	var actorArg any = nil
	if actorUserID != nil {
		actorArg = *actorUserID
	}
	var targetTypeArg any = nil
	if strings.TrimSpace(targetType) != "" {
		targetTypeArg = targetType
	}
	var targetIDArg any = nil
	if strings.TrimSpace(targetID) != "" {
		targetIDArg = targetID
	}
	var metadataArg any = nil
	if strings.TrimSpace(metadataJSON) != "" {
		metadataArg = metadataJSON
	}

	_, err := execDB(db, `
		INSERT INTO audit_logs(team_id, actor_user_id, action, target_type, target_id, metadata_json)
		VALUES(?, ?, ?, ?, ?, ?)
	`, teamArg, actorArg, action, targetTypeArg, targetIDArg, metadataArg)
	return err
}

func int64Ptr(v int64) *int64 { return &v }

func nullInt64ToAny(v sql.NullInt64) any {
	if !v.Valid {
		return nil
	}
	return v.Int64
}

func nullInt64ToString(v sql.NullInt64) string {
	if !v.Valid {
		return ""
	}
	return strconv.FormatInt(v.Int64, 10)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func execDB(db *sql.DB, query string, args ...any) (sql.Result, error) {
	return db.Exec(dbconn.Rebind(sqlDialect, query), args...)
}

func queryDB(db *sql.DB, query string, args ...any) (*sql.Rows, error) {
	return db.Query(dbconn.Rebind(sqlDialect, query), args...)
}

func queryRowDB(db *sql.DB, query string, args ...any) *sql.Row {
	return db.QueryRow(dbconn.Rebind(sqlDialect, query), args...)
}

func execTx(tx *sql.Tx, query string, args ...any) (sql.Result, error) {
	return tx.Exec(dbconn.Rebind(sqlDialect, query), args...)
}

func queryTx(tx *sql.Tx, query string, args ...any) (*sql.Rows, error) {
	return tx.Query(dbconn.Rebind(sqlDialect, query), args...)
}

func queryRowTx(tx *sql.Tx, query string, args ...any) *sql.Row {
	return tx.QueryRow(dbconn.Rebind(sqlDialect, query), args...)
}

func insertIDDB(db *sql.DB, insertSQL string, args ...any) (int64, error) {
	if sqlDialect == dbconn.DialectPostgres {
		var id int64
		err := queryRowDB(db, insertSQL+" RETURNING id", args...).Scan(&id)
		return id, err
	}
	res, err := execDB(db, insertSQL, args...)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func insertIDTx(tx *sql.Tx, insertSQL string, args ...any) (int64, error) {
	if sqlDialect == dbconn.DialectPostgres {
		var id int64
		err := queryRowTx(tx, insertSQL+" RETURNING id", args...).Scan(&id)
		return id, err
	}
	res, err := execTx(tx, insertSQL, args...)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func floatOrZero(v sql.NullFloat64) float64 {
	if !v.Valid {
		return 0
	}
	return v.Float64
}

func stringOrEmpty(v sql.NullString) string {
	if !v.Valid {
		return ""
	}
	return v.String
}

func handleAppPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>CS2 Product MVP</title>
  <style>
    :root { --bg:#f5f7fb; --card:#ffffff; --ink:#111827; --muted:#6b7280; --accent:#0f766e; --line:#dbe1ea; --ok:#0f766e; --warn:#b45309; --bad:#b91c1c; }
    body { margin:0; background:linear-gradient(145deg,#eef7ff,#f8fbf4); color:var(--ink); font-family: "Segoe UI", "Helvetica Neue", sans-serif; }
    .wrap { max-width: 980px; margin: 28px auto; padding: 0 16px; }
    .card { background:var(--card); border:1px solid var(--line); border-radius:14px; padding:16px; margin-bottom:16px; box-shadow:0 10px 28px rgba(15,23,42,0.06); }
    h1 { margin:0 0 12px; font-size:28px; }
    h2 { margin:0 0 12px; font-size:18px; }
    label { font-size:13px; color:var(--muted); display:block; margin-bottom:4px; }
    input { width:100%; box-sizing:border-box; padding:10px; border:1px solid var(--line); border-radius:10px; margin-bottom:10px; }
    button { border:0; padding:10px 14px; border-radius:10px; background:var(--accent); color:#fff; cursor:pointer; }
    button.ghost { background:#334155; }
    table { width:100%; border-collapse:collapse; }
    th,td { border-bottom:1px solid var(--line); text-align:left; padding:10px 8px; font-size:13px; }
    .row { display:grid; grid-template-columns:1fr 1fr; gap:12px; }
    .muted { color:var(--muted); font-size:13px; }
    pre { background:#0b1220; color:#ccf0e8; padding:10px; border-radius:10px; overflow:auto; font-size:12px; }
    .kpi-grid { display:grid; grid-template-columns:repeat(5, minmax(120px,1fr)); gap:10px; margin-top:12px; }
    .kpi { border:1px solid var(--line); border-radius:12px; padding:10px; background:#f8fafc; }
    .kpi .label { font-size:11px; color:var(--muted); text-transform:uppercase; letter-spacing:.04em; }
    .kpi .value { font-size:22px; font-weight:700; margin-top:4px; }
    .kpi.ok .value { color:var(--ok); }
    .kpi.warn .value { color:var(--warn); }
    .kpi.bad .value { color:var(--bad); }
    .trend-chip { display:inline-block; padding:4px 8px; border-radius:999px; font-size:12px; font-weight:600; margin-right:6px; }
    .trend-up { background:#fee2e2; color:#991b1b; }
    .trend-down { background:#dcfce7; color:#166534; }
    .trend-flat { background:#e2e8f0; color:#334155; }
    @media (max-width: 900px) { .kpi-grid { grid-template-columns:repeat(2, minmax(120px,1fr)); } }
  </style>
</head>
<body>
  <div class="wrap">
    <h1>CS2 Product MVP</h1>

    <div class="card">
      <h2>Login</h2>
      <div class="row">
        <div>
          <label>Email</label>
          <input id="loginEmail" value="admin@local">
        </div>
        <div>
          <label>Password</label>
          <input id="loginPassword" type="password" value="admin123">
        </div>
      </div>
      <button onclick="login()">Login</button>
      <button class="ghost" onclick="logout()">Logout</button>
      <p id="authOut" class="muted">Not authenticated</p>
      <hr>
      <div class="row">
        <div>
          <label>Current Password</label>
          <input id="currentPassword" type="password" placeholder="current password">
        </div>
        <div>
          <label>New Password</label>
          <input id="newPassword" type="password" placeholder="new password">
        </div>
      </div>
      <button class="ghost" onclick="changePassword()">Change Password</button>
    </div>

    <div class="card">
      <h2>Team Access</h2>
      <div class="row">
        <div>
          <label>Member Email</label>
          <input id="memberEmail" placeholder="analyst@local">
        </div>
        <div>
          <label>Member Name</label>
          <input id="memberName" placeholder="Analyst User">
        </div>
      </div>
      <div class="row">
        <div>
          <label>Member Password</label>
          <input id="memberPassword" type="password" placeholder="at least 6 chars">
        </div>
        <div>
          <label>Role</label>
          <input id="memberRole" placeholder="viewer / analyst / coach / manager">
        </div>
      </div>
      <button onclick="createMember()">Create/Update Member</button>
      <button class="ghost" onclick="listMembers()">List Members</button>
      <table>
        <thead><tr><th>User ID</th><th>Email</th><th>Name</th><th>Role</th><th>Action</th></tr></thead>
        <tbody id="membersRows"></tbody>
      </table>
      <pre id="membersOut">No members loaded</pre>
    </div>

    <div class="card">
      <h2>Team Settings</h2>
      <div class="row">
        <div>
          <label>Team ID</label>
          <input id="teamId" value="1">
        </div>
        <div>
          <label>Timezone</label>
          <input id="timezone" value="America/Sao_Paulo">
        </div>
      </div>
      <label>Demos Folder Path</label>
      <input id="demosPath" placeholder="/Users/.../demos">
      <button onclick="saveSettings()">Save Settings</button>
      <p id="settingsOut" class="muted"></p>
    </div>

    <div class="card">
      <h2>Detected Demos</h2>
      <div class="row">
        <div>
          <label>Session for ingest (optional)</label>
          <select id="ingestSessionSelect" style="width:100%; box-sizing:border-box; padding:10px; border:1px solid var(--line); border-radius:10px; margin-bottom:10px;">
            <option value="">No session selected</option>
          </select>
          <input id="ingestSessionId" placeholder="ex: 3 (manual fallback)">
        </div>
        <div>
          <label>Match Type (optional)</label>
          <input id="ingestMatchType" placeholder="practice or official">
          <button class="ghost" onclick="loadSessionsForIngest()">Load Sessions</button>
        </div>
      </div>
      <button onclick="scanDemos()">Scan Folder</button>
      <button class="ghost" onclick="loadDetected()">Refresh List</button>
      <p id="scanOut" class="muted"></p>
      <table>
        <thead><tr><th>ID</th><th>File</th><th>Status</th><th>Action</th></tr></thead>
        <tbody id="rows"></tbody>
      </table>
    </div>

    <div class="card">
      <h2>Team Summary (Stats)</h2>
      <div class="row">
        <div>
          <label>Session ID filter (optional)</label>
          <input id="statsSessionId" placeholder="ex: 12">
        </div>
        <div>
          <label>Match Type filter (optional)</label>
          <input id="statsKind" placeholder="practice or official">
        </div>
      </div>
      <button onclick="loadTeamSummary()">Load Summary</button>
      <pre id="summaryOut">No data</pre>
    </div>

    <div class="card">
      <h2>Sessions + Google</h2>
      <div class="row">
        <div>
          <label>Session Title</label>
          <input id="sessionTitle" value="Treino Tatico">
        </div>
        <div>
          <label>Kind</label>
          <input id="sessionKind" value="practice">
        </div>
      </div>
      <div class="row">
        <div>
          <label>Starts At (ISO)</label>
          <input id="sessionStarts" value="2026-02-26T18:00:00-03:00">
        </div>
        <div>
          <label>Ends At (ISO)</label>
          <input id="sessionEnds" value="2026-02-26T21:00:00-03:00">
        </div>
      </div>
      <label>YouTube URL</label>
      <input id="sessionYoutube" placeholder="https://youtube.com/...">
      <button onclick="createSession()">Create Session</button>
      <button class="ghost" onclick="listSessions()">List Sessions</button>
      <hr>
      <label>Google Access Token (mock)</label>
      <input id="googleToken" placeholder="token">
      <button onclick="connectGoogle()">Connect Google</button>
      <button onclick="syncGoogle()">Sync Google</button>
      <table>
        <thead><tr><th>ID</th><th>Kind</th><th>Title</th><th>Starts</th><th>Actions</th></tr></thead>
        <tbody id="sessionsRows"></tbody>
      </table>
      <pre id="sessionsOut">No data</pre>
    </div>

    <div class="card">
      <h2>Jobs Monitor</h2>
      <div class="row">
        <div>
          <label>Type Filter</label>
          <input id="jobsType" placeholder="ingest_demo or sync_google_calendar">
        </div>
        <div>
          <label>Status Filter</label>
          <input id="jobsStatus" placeholder="pending/running/done/failed">
        </div>
      </div>
      <button onclick="loadJobs()">Refresh Jobs</button>
      <button class="ghost" onclick="loadJobsSummary()">Load Summary</button>
      <button class="ghost" onclick="createJobsSnapshot()">Create Snapshot</button>
      <button class="ghost" onclick="loadJobsHistory()">Load History</button>
      <button class="ghost" id="autoRefreshBtn" onclick="toggleAutoRefresh()">Auto refresh: ON</button>
      <div id="kpiBoard" class="kpi-grid"></div>
      <p id="trendLine" class="muted"></p>
      <div class="row">
        <div>
          <label>Retry Job ID</label>
          <input id="retryJobId" placeholder="ex: 12">
        </div>
        <div style="display:flex; align-items:end;">
          <button onclick="retryJob()">Retry Job</button>
        </div>
      </div>
      <div class="row">
        <div>
          <label>Cancel Job ID</label>
          <input id="cancelJobId" placeholder="ex: 12">
        </div>
        <div style="display:flex; align-items:end;">
          <button class="ghost" onclick="cancelJob()">Cancel Job</button>
        </div>
      </div>
      <pre id="jobsOut">No data</pre>
      <pre id="jobsSummaryOut">No summary</pre>
      <pre id="jobsHistoryOut">No history</pre>
      <pre id="jobsTrendOut">No trend</pre>
    </div>

    <div class="card">
      <h2>Audit Logs</h2>
      <div class="row">
        <div>
          <label>Action filter (optional)</label>
          <input id="auditAction" placeholder="ex: demo.ingest_queued">
        </div>
        <div>
          <label>Actor User ID (optional)</label>
          <input id="auditActorUserId" placeholder="ex: 1">
        </div>
      </div>
      <button onclick="loadAuditLogs()">Load Audit Logs</button>
      <button class="ghost" onclick="exportAuditLogsCSV()">Export CSV</button>
      <pre id="auditOut">No audit data</pre>
    </div>
  </div>

  <script>
    function sessionToken() { return localStorage.getItem('cs2_session_token') || ''; }
    function setSessionToken(token) {
      if (!token) localStorage.removeItem('cs2_session_token');
      else localStorage.setItem('cs2_session_token', token);
    }
    function api(path, opts) {
      const finalOpts = opts || {};
      finalOpts.headers = finalOpts.headers || {};
      const token = sessionToken();
      if (token) finalOpts.headers['Authorization'] = 'Bearer ' + token;
      return fetch(path, finalOpts).then(r => r.json());
    }
    function teamId(){ return document.getElementById('teamId').value || '1'; }
    let autoRefreshEnabled = true;
    let autoRefreshHandle = null;
    let sessionsCache = [];

    async function login() {
      const out = await api('/v1/auth/login', {
        method:'POST',
        headers:{'Content-Type':'application/json'},
        body: JSON.stringify({
          email: document.getElementById('loginEmail').value.trim(),
          password: document.getElementById('loginPassword').value
        })
      });
      if (out.token) {
        setSessionToken(out.token);
        await loadMe();
        await refreshOpsBoard();
        await loadSessionsForIngest();
      } else {
        document.getElementById('authOut').textContent = JSON.stringify(out);
      }
    }

    async function logout() {
      try { await api('/v1/auth/logout', {method:'POST'}); } catch (_) {}
      setSessionToken('');
      document.getElementById('authOut').textContent = 'Not authenticated';
    }

    async function changePassword() {
      const out = await api('/v1/auth/change-password', {
        method:'POST',
        headers:{'Content-Type':'application/json'},
        body: JSON.stringify({
          current_password: document.getElementById('currentPassword').value,
          new_password: document.getElementById('newPassword').value
        })
      });
      document.getElementById('authOut').textContent = JSON.stringify(out);
    }

    async function loadMe() {
      const out = await api('/v1/auth/me');
      if (out.user_id) {
        document.getElementById('authOut').textContent = 'Logged as ' + out.email + ' (user_id=' + out.user_id + ')';
      } else {
        document.getElementById('authOut').textContent = 'Not authenticated';
      }
      return out;
    }

    async function saveSettings() {
      const id = teamId();
      const body = {
        demos_path: document.getElementById('demosPath').value,
        timezone: document.getElementById('timezone').value
      };
      const out = await api('/v1/teams/' + id + '/settings', {
        method:'PATCH',
        headers:{'Content-Type':'application/json'},
        body: JSON.stringify(body)
      });
      document.getElementById('settingsOut').textContent = JSON.stringify(out);
    }

    async function scanDemos() {
      const out = await api('/v1/teams/' + teamId() + '/demos/scan', {method:'POST'});
      document.getElementById('scanOut').textContent = JSON.stringify(out);
      await loadDetected();
    }

    async function queueIngest(sourceId) {
      const sessionRaw = document.getElementById('ingestSessionId').value.trim();
      const matchType = document.getElementById('ingestMatchType').value.trim();
      const payload = {};
      if (sessionRaw) payload.session_id = Number(sessionRaw);
      if (matchType) payload.match_type = matchType;
      await api('/v1/teams/' + teamId() + '/demos/' + sourceId + '/ingest', {
        method:'POST',
        headers:{'Content-Type':'application/json'},
        body: JSON.stringify(payload)
      });
      await loadDetected();
    }

    async function loadDetected() {
      const out = await api('/v1/teams/' + teamId() + '/demos/detected');
      const tbody = document.getElementById('rows');
      tbody.innerHTML = '';
      (out.items || []).forEach(item => {
        const tr = document.createElement('tr');
        tr.innerHTML =
          '<td>' + item.id + '</td>' +
          '<td>' + item.file_path + '</td>' +
          '<td>' + item.status + '</td>' +
          '<td><button onclick="queueIngest(' + item.id + ')">Queue Ingest</button></td>';
        tbody.appendChild(tr);
      });
    }

    async function loadTeamSummary() {
      const params = new URLSearchParams();
      const sessionID = document.getElementById('statsSessionId').value.trim();
      const kind = document.getElementById('statsKind').value.trim();
      if (sessionID) params.set('session_id', sessionID);
      if (kind) params.set('kind', kind);
      const q = params.toString();
      const out = await api('/v1/teams/' + teamId() + '/stats/team' + (q ? ('?' + q) : ''));
      document.getElementById('summaryOut').textContent = JSON.stringify(out, null, 2);
    }

    async function createSession() {
      const payload = {
        kind: document.getElementById('sessionKind').value,
        title: document.getElementById('sessionTitle').value,
        starts_at: document.getElementById('sessionStarts').value,
        ends_at: document.getElementById('sessionEnds').value,
        youtube_url: document.getElementById('sessionYoutube').value
      };
      const out = await api('/v1/teams/' + teamId() + '/sessions', {
        method: 'POST',
        headers: {'Content-Type':'application/json'},
        body: JSON.stringify(payload)
      });
      document.getElementById('sessionsOut').textContent = JSON.stringify(out, null, 2);
    }

    async function listSessions() {
      const out = await api('/v1/teams/' + teamId() + '/sessions');
      document.getElementById('sessionsOut').textContent = JSON.stringify(out, null, 2);
      renderSessionsTable(out.items || []);
    }

    async function loadSessionsForIngest() {
      const out = await api('/v1/teams/' + teamId() + '/sessions');
      sessionsCache = out.items || [];
      const select = document.getElementById('ingestSessionSelect');
      select.innerHTML = '<option value="">No session selected</option>';
      sessionsCache.forEach(item => {
        const opt = document.createElement('option');
        opt.value = String(item.id);
        opt.textContent = '#' + item.id + ' | ' + item.kind + ' | ' + item.title + ' | ' + item.starts_at;
        select.appendChild(opt);
      });
      document.getElementById('sessionsOut').textContent = JSON.stringify(out, null, 2);
      renderSessionsTable(out.items || []);
    }

    async function createMember() {
      const out = await api('/v1/teams/' + teamId() + '/members', {
        method:'POST',
        headers:{'Content-Type':'application/json'},
        body: JSON.stringify({
          email: document.getElementById('memberEmail').value.trim(),
          full_name: document.getElementById('memberName').value.trim(),
          password: document.getElementById('memberPassword').value,
          role: document.getElementById('memberRole').value.trim()
        })
      });
      document.getElementById('membersOut').textContent = JSON.stringify(out, null, 2);
      await listMembers();
    }

    async function listMembers() {
      const out = await api('/v1/teams/' + teamId() + '/members');
      document.getElementById('membersOut').textContent = JSON.stringify(out, null, 2);
      renderMembersTable(out.items || []);
    }

    async function resetMemberPassword(userId) {
      const newPass = prompt('New password for user ' + userId + ' (min 6 chars):');
      if (!newPass) return;
      const out = await api('/v1/teams/' + teamId() + '/members/' + userId + '/reset-password', {
        method:'POST',
        headers:{'Content-Type':'application/json'},
        body: JSON.stringify({new_password: newPass})
      });
      document.getElementById('membersOut').textContent = JSON.stringify(out, null, 2);
      await listMembers();
    }

    function renderMembersTable(items) {
      const tbody = document.getElementById('membersRows');
      tbody.innerHTML = '';
      items.forEach(item => {
        const tr = document.createElement('tr');
        tr.innerHTML =
          '<td>' + item.user_id + '</td>' +
          '<td>' + item.email + '</td>' +
          '<td>' + item.full_name + '</td>' +
          '<td>' + item.role + '</td>' +
          '<td><button class="ghost" onclick="resetMemberPassword(' + item.user_id + ')">Reset Password</button></td>';
        tbody.appendChild(tr);
      });
    }

    function renderSessionsTable(items) {
      const tbody = document.getElementById('sessionsRows');
      tbody.innerHTML = '';
      items.forEach(item => {
        const safeKind = (item.kind || '').replace(/'/g, "\\'");
        const safeVideo = (item.youtube_url || '').replace(/'/g, "\\'");
        const tr = document.createElement('tr');
        tr.innerHTML =
          '<td>' + item.id + '</td>' +
          '<td>' + item.kind + '</td>' +
          '<td>' + item.title + '</td>' +
          '<td>' + item.starts_at + '</td>' +
          '<td>' +
            '<button onclick="analyzeSession(' + item.id + ', \'' + safeKind + '\')">Analyze</button> ' +
            '<button class="ghost" onclick="useSessionForIngest(' + item.id + ', \'' + safeKind + '\')">Use for ingest</button> ' +
            '<button class="ghost" onclick="openSessionVideo(\'' + safeVideo + '\')">Open video</button>' +
          '</td>';
        tbody.appendChild(tr);
      });
    }

    async function analyzeSession(sessionId, kind) {
      document.getElementById('statsSessionId').value = String(sessionId);
      if (kind) {
        document.getElementById('statsKind').value = kind;
      }
      await loadTeamSummary();
      window.scrollTo({ top: document.getElementById('summaryOut').offsetTop - 120, behavior: 'smooth' });
    }

    function useSessionForIngest(sessionId, kind) {
      document.getElementById('ingestSessionId').value = String(sessionId);
      document.getElementById('ingestMatchType').value = kind || '';
      const select = document.getElementById('ingestSessionSelect');
      if (select) {
        select.value = String(sessionId);
      }
      window.scrollTo({ top: document.getElementById('rows').offsetTop - 160, behavior: 'smooth' });
    }

    function openSessionVideo(url) {
      if (!url) {
        document.getElementById('sessionsOut').textContent = 'This session has no video URL.';
        return;
      }
      window.open(url, '_blank', 'noopener');
    }

    async function connectGoogle() {
      const out = await api('/v1/teams/' + teamId() + '/integrations/google/connect', {
        method: 'POST',
        headers: {'Content-Type':'application/json'},
        body: JSON.stringify({access_token: document.getElementById('googleToken').value})
      });
      document.getElementById('sessionsOut').textContent = JSON.stringify(out, null, 2);
    }

    async function syncGoogle() {
      const out = await api('/v1/teams/' + teamId() + '/integrations/google/sync', {method:'POST'});
      document.getElementById('sessionsOut').textContent = JSON.stringify(out, null, 2);
    }

    async function loadJobs() {
      const params = new URLSearchParams();
      const type = document.getElementById('jobsType').value.trim();
      const status = document.getElementById('jobsStatus').value.trim();
      if (type) params.set('type', type);
      if (status) params.set('status', status);
      params.set('limit', '50');
      const out = await api('/v1/teams/' + teamId() + '/jobs?' + params.toString());
      document.getElementById('jobsOut').textContent = JSON.stringify(out, null, 2);
    }

    async function loadJobsSummary() {
      const out = await api('/v1/teams/' + teamId() + '/jobs/summary');
      document.getElementById('jobsSummaryOut').textContent = JSON.stringify(out, null, 2);
      renderKpis(out.summary || {});
    }

    async function createJobsSnapshot() {
      const out = await api('/v1/teams/' + teamId() + '/jobs/summary/snapshot', {method:'POST'});
      document.getElementById('jobsSummaryOut').textContent = JSON.stringify(out, null, 2);
      renderKpis((out.summary || {}));
      await loadJobsHistory();
    }

    async function loadJobsHistory() {
      const out = await api('/v1/teams/' + teamId() + '/jobs/summary/history?limit=30');
      document.getElementById('jobsHistoryOut').textContent = JSON.stringify(out, null, 2);
      renderTrend(out.items || []);
    }

    function renderTrend(items) {
      if (!items.length) {
        document.getElementById('jobsTrendOut').textContent = 'No trend data';
        document.getElementById('trendLine').textContent = 'Sem historico suficiente para tendencia.';
        return;
      }
      const latest = items[0];
      const previous = items.slice(1, 8);

      const avg = (arr, key) => {
        if (!arr.length) return 0;
        return arr.reduce((acc, x) => acc + (Number(x[key]) || 0), 0) / arr.length;
      };
      const prevFailureAvg = avg(previous, 'failure_rate');
      const prevRetryingAvg = avg(previous, 'retrying');
      const latestFailure = Number(latest.failure_rate) || 0;
      const latestRetrying = Number(latest.retrying) || 0;
      const failureDelta = latestFailure - prevFailureAvg;
      const retryingDelta = latestRetrying - prevRetryingAvg;

      const trendLabel = (delta) => {
        if (delta > 0.01) return 'up';
        if (delta < -0.01) return 'down';
        return 'flat';
      };

      const trend = {
        snapshot_date: latest.snapshot_date,
        failure_rate_latest: latestFailure,
        failure_rate_prev7_avg: Number(prevFailureAvg.toFixed(2)),
        failure_rate_delta: Number(failureDelta.toFixed(2)),
        failure_rate_trend: trendLabel(failureDelta),
        retrying_latest: latestRetrying,
        retrying_prev7_avg: Number(prevRetryingAvg.toFixed(2)),
        retrying_delta: Number(retryingDelta.toFixed(2)),
        retrying_trend: trendLabel(retryingDelta)
      };

      document.getElementById('jobsTrendOut').textContent = JSON.stringify(trend, null, 2);
      const failureChipClass = trend.failure_rate_trend === 'up' ? 'trend-up' : (trend.failure_rate_trend === 'down' ? 'trend-down' : 'trend-flat');
      const retryChipClass = trend.retrying_trend === 'up' ? 'trend-up' : (trend.retrying_trend === 'down' ? 'trend-down' : 'trend-flat');
      document.getElementById('trendLine').innerHTML =
        '<span class="trend-chip ' + failureChipClass + '">Falha: ' + trend.failure_rate_trend + ' (' + trend.failure_rate_delta + ')</span>' +
        '<span class="trend-chip ' + retryChipClass + '">Retry: ' + trend.retrying_trend + ' (' + trend.retrying_delta + ')</span>' +
        '<span>Base: ultimos 7 snapshots</span>';
    }

    function renderKpis(summary) {
      const total = Number(summary.total || 0);
      const failed = Number(summary.failed || 0);
      const pending = Number(summary.pending || 0);
      const retrying = Number(summary.retrying || 0);
      const failureRate = Number(summary.failure_rate || 0);

      const board = document.getElementById('kpiBoard');
      board.innerHTML = [
        kpiCard('Jobs total', total, 'ok'),
        kpiCard('Falhas', failed, failed > 0 ? 'bad' : 'ok'),
        kpiCard('Pendentes', pending, pending > 10 ? 'warn' : 'ok'),
        kpiCard('Retrying', retrying, retrying > 0 ? 'warn' : 'ok'),
        kpiCard('Failure rate', failureRate.toFixed(1) + '%', failureRate >= 20 ? 'bad' : (failureRate > 5 ? 'warn' : 'ok'))
      ].join('');
    }

    function kpiCard(label, value, level) {
      return '<div class="kpi ' + level + '"><div class="label">' + label + '</div><div class="value">' + value + '</div></div>';
    }

    async function retryJob() {
      const jobId = document.getElementById('retryJobId').value.trim();
      if (!jobId) return;
      const out = await api('/v1/teams/' + teamId() + '/jobs/' + jobId + '/retry', {method:'POST'});
      document.getElementById('jobsOut').textContent = JSON.stringify(out, null, 2);
      await loadJobs();
    }

    async function cancelJob() {
      const jobId = document.getElementById('cancelJobId').value.trim();
      if (!jobId) return;
      const out = await api('/v1/teams/' + teamId() + '/jobs/' + jobId + '/cancel', {method:'POST'});
      document.getElementById('jobsOut').textContent = JSON.stringify(out, null, 2);
      await loadJobs();
    }

    async function loadAuditLogs() {
      const params = new URLSearchParams();
      const action = document.getElementById('auditAction').value.trim();
      const actor = document.getElementById('auditActorUserId').value.trim();
      if (action) params.set('action', action);
      if (actor) params.set('actor_user_id', actor);
      params.set('limit', '50');
      const out = await api('/v1/teams/' + teamId() + '/audit-logs?' + params.toString());
      document.getElementById('auditOut').textContent = JSON.stringify(out, null, 2);
    }

    async function exportAuditLogsCSV() {
      const params = new URLSearchParams();
      const action = document.getElementById('auditAction').value.trim();
      const actor = document.getElementById('auditActorUserId').value.trim();
      if (action) params.set('action', action);
      if (actor) params.set('actor_user_id', actor);
      params.set('limit', '500');

      const token = sessionToken();
      const resp = await fetch('/v1/teams/' + teamId() + '/audit-logs/export?' + params.toString(), {
        headers: token ? {'Authorization': 'Bearer ' + token} : {}
      });
      if (!resp.ok) {
        const txt = await resp.text();
        document.getElementById('auditOut').textContent = txt || ('Export failed: HTTP ' + resp.status);
        return;
      }
      const blob = await resp.blob();
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = 'audit_logs.csv';
      document.body.appendChild(a);
      a.click();
      a.remove();
      URL.revokeObjectURL(url);
    }

    document.addEventListener('change', (ev) => {
      if (!ev.target || ev.target.id !== 'ingestSessionSelect') return;
      const sessionID = ev.target.value;
      document.getElementById('ingestSessionId').value = sessionID;
      const selected = sessionsCache.find(s => String(s.id) === sessionID);
      if (selected && selected.kind) {
        document.getElementById('ingestMatchType').value = selected.kind;
      }
    });

    async function refreshOpsBoard() {
      await Promise.all([loadJobs(), loadJobsSummary(), loadJobsHistory()]);
    }

    function startAutoRefresh() {
      stopAutoRefresh();
      autoRefreshHandle = setInterval(() => {
        if (autoRefreshEnabled) {
          refreshOpsBoard().catch(() => {});
        }
      }, 15000);
    }

    function stopAutoRefresh() {
      if (autoRefreshHandle) {
        clearInterval(autoRefreshHandle);
        autoRefreshHandle = null;
      }
    }

    function toggleAutoRefresh() {
      autoRefreshEnabled = !autoRefreshEnabled;
      const btn = document.getElementById('autoRefreshBtn');
      btn.textContent = autoRefreshEnabled ? 'Auto refresh: ON' : 'Auto refresh: OFF';
      if (autoRefreshEnabled) {
        refreshOpsBoard().catch(() => {});
      }
    }

    document.addEventListener('DOMContentLoaded', () => {
      if (sessionToken()) {
        loadMe().then(me => {
          if (me && me.user_id) {
            refreshOpsBoard().catch(() => {});
            loadSessionsForIngest().catch(() => {});
            loadAuditLogs().catch(() => {});
          }
        }).catch(() => {});
      }
      startAutoRefresh();
    });
  </script>
</body>
</html>`))
}
