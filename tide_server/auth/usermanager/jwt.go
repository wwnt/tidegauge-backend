package usermanager

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"tide/tide_server/auth"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// JwtManager implements auth.UserManager using local DB + JWT tokens.
type JwtManager struct {
	db         *sql.DB
	signingKey []byte
	issuer     string
	// token TTL
	expire time.Duration
}

// MinRecommendedSigningKeyBytes is the minimum HS256 secret length recommended by RFC 7518 §3.2.
const MinRecommendedSigningKeyBytes = 32

// ResolveSigningKey returns the JWT HMAC signing key from a configured secret string.
// When configuredSecret is empty/whitespace, a 32-byte ephemeral random key is generated
// and ephemeral is returned as true so the caller can warn operators that active sessions
// will expire on server restart.
func ResolveSigningKey(configuredSecret string) (key []byte, ephemeral bool, err error) {
	if trimmed := strings.TrimSpace(configuredSecret); trimmed != "" {
		return []byte(trimmed), false, nil
	}
	key = make([]byte, MinRecommendedSigningKeyBytes)
	if _, err = rand.Read(key); err != nil {
		return nil, true, err
	}
	return key, true, nil
}

// NewJwt creates a new JwtManager. signingKey must be a secret string.
func NewJwt(db *sql.DB, signingKey []byte, issuer string, expire time.Duration) *JwtManager {
	return &JwtManager{db: db, signingKey: signingKey, issuer: issuer, expire: expire}
}

// CheckUserPwd checks username/password against stored password hashes in users.password_hash.
// 待审批/已禁用的账号（role < NormalUser）一律视为校验失败，不能登录——
// 与 Keycloak 模式下禁用账号拿不到令牌的行为一致。
func (j *JwtManager) CheckUserPwd(username, password string) bool {
	if username == "" || password == "" {
		return false
	}
	var (
		hash string
		role int
	)
	err := j.db.QueryRow("select password_hash, role from users where username=$1", username).Scan(&hash, &role)
	if err != nil {
		return false
	}
	if hash == "" {
		return false
	}
	if !verifyPasswordHash(password, hash) {
		return false
	}
	return role >= auth.NormalUser
}

// Authenticate verifies credentials and returns a signed JWT token payload.
func (j *JwtManager) Authenticate(_ context.Context, username, password string) (auth.TokenResponse, error) {
	if !j.CheckUserPwd(username, password) {
		return auth.TokenResponse{}, auth.ErrInvalidCredentials
	}
	now := time.Now()
	exp := now.Add(j.expire)
	claims := jwt.RegisteredClaims{
		Subject:   username,
		Issuer:    j.issuer,
		IssuedAt:  jwt.NewNumericDate(now),
		ExpiresAt: jwt.NewNumericDate(exp),
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString(j.signingKey)
	if err != nil {
		return auth.TokenResponse{}, err
	}
	return auth.TokenResponse{
		AccessToken:      signed,
		TokenType:        "Bearer",
		ExpiresIn:        int(j.expire.Seconds()),
		RefreshExpiresIn: 0,
		RefreshToken:     "",
	}, nil
}

// Revoke currently has no server-side JWT revocation state.
func (j *JwtManager) Revoke(_ context.Context, _ string) error {
	return nil
}

// Login reads username/password from form and returns a JSON token compatible with upstreamauth clients.
func (j *JwtManager) Login(r *http.Request, w http.ResponseWriter) {
	resp, err := j.Authenticate(r.Context(), r.PostFormValue("username"), r.PostFormValue("password"))
	if err != nil {
		if errors.Is(err, auth.ErrInvalidCredentials) {
			w.WriteHeader(http.StatusUnauthorized)
		} else {
			w.WriteHeader(http.StatusInternalServerError)
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// Logout currently has no server-side token revocation; respond with 204.
func (j *JwtManager) Logout(_ *http.Request, w http.ResponseWriter) {
	w.WriteHeader(http.StatusNoContent)
}

// GetLoginUser extracts token from Authorization header (Bearer), cookie "token", or query param "token" and validates it.
func (j *JwtManager) GetLoginUser(r *http.Request) (string, error) {
	var tokenStr string
	if authHeader := r.Header.Get("Authorization"); strings.HasPrefix(authHeader, BearerPrefix) {
		tokenStr = authHeader[BearerPrefixLen:]
	} else if c, err := r.Cookie("token"); err == nil && c.Value != "" {
		tokenStr = c.Value
	} else if t := r.URL.Query().Get("token"); t != "" {
		tokenStr = t
	} else {
		return "", nil
	}
	if tokenStr == "" {
		return "", nil
	}
	// parse
	parsed, err := jwt.ParseWithClaims(tokenStr, &jwt.RegisteredClaims{}, func(token *jwt.Token) (any, error) {
		// ensure method
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, errors.New("unexpected signing method")
		}
		return j.signingKey, nil
	})
	if err != nil {
		return "", nil
	}
	if claims, ok := parsed.Claims.(*jwt.RegisteredClaims); ok && parsed.Valid {
		return claims.Subject, nil
	}
	return "", nil
}

// AddUser inserts the user into the DB and stores an PHC password hash.
func (j *JwtManager) AddUser(user auth.User) error {
	if user.Username == "" || user.Password == "" {
		return auth.ErrUserEmpty
	}
	user.Username = strings.ToLower(user.Username)
	user.Email = strings.ToLower(user.Email)
	pwHash, err := createPasswordHash(user.Password)
	if err != nil {
		return err
	}
	tx, err := j.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// store password hash and metadata
	_, err = tx.Exec("insert into users(username, password_hash, role, email, live_camera) values ($1,$2,$3,$4,$5)", user.Username, pwHash, user.Role, user.Email, user.LiveCamera)
	if err != nil {
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23505" { //ERROR: duplicate key value violates unique constraint "users_username_uindex" (SQLSTATE 23505)
			return auth.ErrUserDuplicate
		}
		return err
	}
	return tx.Commit()
}

// EditUserBaseInfo updates email and optionally password.
func (j *JwtManager) EditUserBaseInfo(user auth.UserBaseInfo) error {
	if user.Username == "" {
		return auth.ErrUserEmpty
	}
	if user.Password == "" {
		res, err := j.db.Exec("update users set email=$2 where username=$1", user.Username, user.Email)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return auth.ErrUserNotFound
		}
		return nil
	}
	pwHash, err := createPasswordHash(user.Password)
	if err != nil {
		return err
	}
	res, err := j.db.Exec("update users set email=$2, password_hash=$3 where username=$1", user.Username, user.Email, pwHash)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return auth.ErrUserNotFound
	}
	return nil
}

// EditUser updates role/email/live_camera and optionally password.
func (j *JwtManager) EditUser(user auth.User) error {
	if user.Username == "" {
		return auth.ErrUserEmpty
	}
	tx, err := j.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec("update users set role=$2, email=$3, live_camera=$4 where username=$1", user.Username, user.Role, user.Email, user.LiveCamera)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return auth.ErrUserNotFound
	}
	if user.Password != "" {
		pwHash, err := createPasswordHash(user.Password)
		if err != nil {
			return err
		}
		_, err = tx.Exec("update users set password_hash=$2 where username=$1", user.Username, pwHash)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListUsers lists users by condition as in Keycloak implementation.
func (j *JwtManager) ListUsers(condition int, role int) (users []auth.User, err error) {
	return listUsersFromDB(j.db, condition, role)
}

// GetUser returns stored user metadata.
func (j *JwtManager) GetUser(username string) (auth.User, error) {
	return getUserFromDB(j.db, username)
}

// DelUser removes user row from database.
func (j *JwtManager) DelUser(username string) error {
	res, err := j.db.Exec("delete from users where username=$1", username)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return auth.ErrUserNotFound
	}
	return nil
}
