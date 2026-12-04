package usermanager

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"tide/tide_server/auth"
	"time"

	"github.com/Nerzal/gocloak/v13"
	"github.com/jackc/pgx/v5/pgconn"
)

type Keycloak struct {
	db                             *sql.DB
	client                         *gocloak.GoCloak
	basePath                       string
	masterUsername, masterPassword string
	realm, clientId, clientSecret  string
	// httpClient 用于令牌自省。必须带超时：每个需要登录的请求都会走一次自省，
	// Keycloak 挂起时不能把所有接口一起拖住。
	httpClient *http.Client
}

// keycloakHTTPTimeout 是访问 Keycloak（令牌自省）的超时。
const keycloakHTTPTimeout = 15 * time.Second

// adminLogin 以 master realm 管理员身份登录并返回访问令牌。
//
// 令牌只作为返回值在一次调用内使用，不保存在结构体上：用户管理接口会并发调用
// （/applyAccount 甚至不需要登录），共享字段既有数据竞争，登录失败时还会被置成 nil，
// 让另一个正在进行中的请求空指针崩溃。
func (k *Keycloak) adminLogin(ctx context.Context) (string, error) {
	token, err := k.client.LoginAdmin(ctx, k.masterUsername, k.masterPassword, "master")
	if err != nil {
		return "", err
	}
	if token == nil || token.AccessToken == "" {
		return "", errors.New("keycloak admin login returned no access token")
	}
	return token.AccessToken, nil
}

func (k *Keycloak) CheckUserPwd(username, password string) bool {
	ctx := context.Background()
	_, err := k.client.Login(ctx, k.clientId, k.clientSecret, k.realm, username, password)
	return err == nil
}

func (k *Keycloak) Authenticate(ctx context.Context, username, password string) (auth.TokenResponse, error) {
	if username == "" || password == "" {
		return auth.TokenResponse{}, auth.ErrInvalidCredentials
	}
	jwt, err := k.client.Login(ctx, k.clientId, k.clientSecret, k.realm, username, password)
	if err != nil {
		return auth.TokenResponse{}, auth.ErrInvalidCredentials
	}
	return auth.TokenResponse{
		AccessToken:      jwt.AccessToken,
		TokenType:        jwt.TokenType,
		ExpiresIn:        jwt.ExpiresIn,
		RefreshToken:     jwt.RefreshToken,
		RefreshExpiresIn: jwt.RefreshExpiresIn,
	}, nil
}

func (k *Keycloak) Revoke(ctx context.Context, refreshToken string) error {
	if refreshToken == "" {
		return nil
	}
	return k.client.Logout(ctx, k.clientId, k.clientSecret, k.realm, refreshToken)
}

func (k *Keycloak) Login(r *http.Request, w http.ResponseWriter) {
	resp, err := k.Authenticate(r.Context(), r.PostFormValue("username"), r.PostFormValue("password"))
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (k *Keycloak) Logout(r *http.Request, w http.ResponseWriter) {
	if err := k.Revoke(r.Context(), r.PostFormValue("refresh_token")); err == nil {
		w.WriteHeader(http.StatusNoContent)
	}
}

const (
	BearerPrefix    = "Bearer "
	BearerPrefixLen = len(BearerPrefix)
)

func (k *Keycloak) GetLoginUser(r *http.Request) (string, error) {
	var token string
	if token = r.Header.Get("Authorization"); strings.HasPrefix(token, BearerPrefix) {
		token = token[BearerPrefixLen:]
	} else if token = r.URL.Query().Get("token"); token != "" {
	} else {
		return "", nil
	}

	var values = make(url.Values)
	values.Set("token", token)
	values.Set("client_id", k.clientId)
	values.Set("client_secret", k.clientSecret)
	resp, err := k.httpClient.PostForm(k.basePath+"/realms/"+k.realm+"/protocol/openid-connect/token/introspect", values)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	var introspect struct {
		Active   bool   `json:"active"`
		Username string `json:"preferred_username"`
	}
	if err = json.NewDecoder(resp.Body).Decode(&introspect); err != nil {
		return "", err
	}
	if !introspect.Active {
		return "", nil
	}
	return introspect.Username, nil
}

func (k *Keycloak) ListUsers(condition int, role int) (users []auth.User, err error) {
	return listUsersFromDB(k.db, condition, role)
}
func (k *Keycloak) getKcUserByUsername(ctx context.Context, adminToken, username string) (gocloak.User, error) {
	kcUsers, err := k.client.GetUsers(ctx, adminToken, k.realm, gocloak.GetUsersParams{Username: &username, Exact: new(true)})
	if err != nil {
		return gocloak.User{}, err
	}
	for _, kcUser := range kcUsers {
		if *kcUser.Username == username {
			return *kcUser, nil
		}
	}
	return gocloak.User{}, auth.ErrUserNotFound
}
func (k *Keycloak) GetUser(username string) (auth.User, error) {
	return getUserFromDB(k.db, username)
}

func (k *Keycloak) AddUser(user auth.User) error {
	if user.Username == "" || user.Password == "" {
		return auth.ErrUserEmpty
	}
	// Username and email can only be in lowercase
	user.Username = strings.ToLower(user.Username)
	user.Email = strings.ToLower(user.Email)
	tx, err := k.db.Begin()
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback()
	}()
	//If the Insert fails in the database, it will return directly
	_, err = tx.Exec("insert into users(username, role, email, live_camera) values ($1,$2,$3,$4)", user.Username, user.Role, user.Email, user.LiveCamera)
	if err != nil {
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23505" { //ERROR: duplicate key value violates unique constraint "users_username_uindex" (SQLSTATE 23505)
			return auth.ErrUserDuplicate
		}
		return err
	}

	ctx := context.Background()
	adminToken, err := k.adminLogin(ctx)
	if err != nil {
		return err
	}

	var enable bool
	if user.Role >= auth.NormalUser {
		enable = true
	}
	kcUser := gocloak.User{
		Username: &user.Username,
		Enabled:  &enable,
	}

	userUUID, err := k.client.CreateUser(ctx, adminToken, k.realm, kcUser)
	if err != nil {
		if apiErr, ok := errors.AsType[*gocloak.APIError](err); !ok || apiErr.Code != http.StatusConflict { // User exists with same username
			return err
		}
		if kcUser, err = k.getKcUserByUsername(ctx, adminToken, user.Username); err != nil {
			return err
		}
		userUUID = *kcUser.ID
		// If there is already a user with the same name, then update
		if *kcUser.Enabled != enable {
			*kcUser.Enabled = enable
			if err = k.client.UpdateUser(ctx, adminToken, k.realm, kcUser); err != nil {
				return err
			}
		}
	}
	if err = k.client.SetPassword(ctx, adminToken, userUUID, k.realm, user.Password, false); err != nil {
		return err
	}
	return tx.Commit()
}

// EditUserBaseInfo edit user basic info and password
func (k *Keycloak) EditUserBaseInfo(user auth.UserBaseInfo) error {
	if user.Username == "" {
		return auth.ErrUserEmpty
	}
	res, err := k.db.Exec("update users set email=$2 where username=$1", user.Username, user.Email)
	if err != nil {
		return err
	} else if n, _ := res.RowsAffected(); n == 0 {
		return auth.ErrUserNotFound
	}
	// change password
	if user.Password != "" {
		ctx := context.Background()
		adminToken, err := k.adminLogin(ctx)
		if err != nil {
			return err
		}
		kcUser, err := k.getKcUserByUsername(ctx, adminToken, user.Username)
		if err != nil {
			if errors.Is(err, auth.ErrUserNotFound) { //almost never happens
				_, _ = k.db.Exec("delete from users where username=$1", user.Username)
				return err
			}
			return err
		}
		if err = k.client.SetPassword(ctx, adminToken, *kcUser.ID, k.realm, user.Password, false); err != nil {
			return err
		}
	}
	return err
}

func (k *Keycloak) EditUser(user auth.User) error {
	if user.Username == "" {
		return auth.ErrUserEmpty
	}
	tx, err := k.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec("update users set role=$2, email=$3, live_camera=$4 where username=$1", user.Username, user.Role, user.Email, user.LiveCamera)
	if err != nil {
		return err
	} else if n, _ := res.RowsAffected(); n == 0 {
		return auth.ErrUserNotFound
	}
	// change password
	ctx := context.Background()
	adminToken, err := k.adminLogin(ctx)
	if err != nil {
		return err
	}
	kcUser, err := k.getKcUserByUsername(ctx, adminToken, user.Username)
	if err != nil {
		if errors.Is(err, auth.ErrUserNotFound) {
			_, err = tx.Exec("delete from users where username=$1", user.Username)
			if err != nil {
				return err
			}
			_ = tx.Commit()
		}
		return err
	}
	var enable bool
	if user.Role >= auth.NormalUser {
		enable = true
	}
	// If this user is found, then update
	if *kcUser.Enabled != enable {
		*kcUser.Enabled = enable
		if err = k.client.UpdateUser(ctx, adminToken, k.realm, kcUser); err != nil {
			return err
		}
	}
	if user.Password != "" {
		if err = k.client.SetPassword(ctx, adminToken, *kcUser.ID, k.realm, user.Password, false); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (k *Keycloak) DelUser(username string) (err error) {
	tx, err := k.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec("delete from users where username=$1", username)
	if err != nil {
		return err
	} else if n, _ := res.RowsAffected(); n == 0 {
		return auth.ErrUserNotFound
	}

	ctx := context.Background()
	adminToken, err := k.adminLogin(ctx)
	if err != nil {
		return err
	}
	kcUser, err := k.getKcUserByUsername(ctx, adminToken, username)
	if err != nil {
		if !errors.Is(err, auth.ErrUserNotFound) {
			return err //Error finding user
		}
	} else {
		//Found a user
		err = k.client.DeleteUser(ctx, adminToken, k.realm, *kcUser.ID)
		if err != nil {
			if apiErr, ok := errors.AsType[*gocloak.APIError](err); !ok || apiErr.Code != http.StatusNotFound {
				return err
			}
		}
	}
	return tx.Commit()
}

func NewKeycloak(db *sql.DB, basePath, masterUsername, masterPassword, realm, clientId, clientSecret string) *Keycloak {
	return &Keycloak{
		db:             db,
		client:         gocloak.NewClient(basePath, gocloak.SetAuthRealms("realms"), gocloak.SetAuthAdminRealms("admin/realms")),
		basePath:       basePath,
		masterUsername: masterUsername,
		masterPassword: masterPassword,
		realm:          realm,
		clientId:       clientId,
		clientSecret:   clientSecret,
		httpClient:     &http.Client{Timeout: keycloakHTTPTimeout},
	}
}
