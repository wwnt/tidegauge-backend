package controller

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"tide/internal/common"
	"tide/tide_server/auth"
	"tide/tide_server/db"

	"github.com/google/uuid"
)

// Login serves the form-urlencoded POST /login compatibility endpoint used by upstreamauth/relay servers.
func Login(w http.ResponseWriter, r *http.Request) {
	userManager.Login(r, w)
}

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func AuthLogin(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if !readJSONOrProblem(w, r, &req) {
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" || req.Password == "" {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "username and password are required")
		return
	}
	resp, err := userManager.Authenticate(r.Context(), req.Username, req.Password)
	if err != nil {
		if errors.Is(err, auth.ErrInvalidCredentials) {
			writeProblem(w, http.StatusUnauthorized, errCodeInvalidCredentials, "invalid username or password")
			return
		}
		slog.Error("Failed to authenticate user", "username", req.Username, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to authenticate user")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

type logoutRequest struct {
	RefreshToken string `json:"refresh_token"`
}

func AuthLogout(w http.ResponseWriter, r *http.Request) {
	var req logoutRequest
	if !readOptionalJSONOrProblem(w, r, &req) {
		return
	}
	if err := userManager.Revoke(r.Context(), req.RefreshToken); err != nil {
		slog.Warn("Failed to revoke session during logout", "username", requestUsername(r), "error", err)
	}
	w.WriteHeader(http.StatusNoContent)
}

type registerRequest struct {
	Username string `json:"username"`
	Email    string `json:"email"`
	Password string `json:"password"`
}

func Register(w http.ResponseWriter, r *http.Request) {
	var req registerRequest
	if !readJSONOrProblem(w, r, &req) {
		return
	}
	username := strings.ToLower(strings.TrimSpace(req.Username))
	email := strings.ToLower(strings.TrimSpace(req.Email))
	if username == "" || req.Password == "" {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "username and password are required")
		return
	}
	newUser := auth.User{
		UserBaseInfo: auth.UserBaseInfo{
			Username: username,
			Password: req.Password,
			Email:    email,
		},
		UserAuthority: auth.UserAuthority{Role: auth.DisabledUser},
	}
	if err := userManager.AddUser(newUser); err != nil {
		slog.Warn("Failed to register account", "username", username, "error", err)
		switch {
		case errors.Is(err, auth.ErrUserDuplicate):
			writeProblem(w, http.StatusConflict, errCodeUsernameExists, "username already exists")
		case errors.Is(err, auth.ErrUserEmpty):
			writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "username and password are required")
		default:
			writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to create account application")
		}
		return
	}
	go func() {
		users, err := userManager.ListUsers(1, auth.Admin)
		if err != nil {
			slog.Error("Failed to list admin users for notification", "error", err)
			return
		}
		var to []string
		for _, user := range users {
			if user.Email == "" {
				continue
			}
			to = append(to, user.Email)
		}
		if err = SendMail(to, "Have a new account application"); err != nil {
			slog.Error("Failed to send notification email", "error", err)
		}
	}()
	newUser.Password = ""
	writeJSON(w, http.StatusCreated, newUser)
}

func GetCurrentUser(w http.ResponseWriter, r *http.Request) {
	user, ok := requestUserInfo(r)
	if !ok {
		writeProblem(w, http.StatusUnauthorized, errCodeUnauthorized, "authentication required")
		return
	}
	user.Password = ""
	writeJSON(w, http.StatusOK, user)
}

type updateCurrentUserRequest struct {
	Email    string `json:"email"`
	Password string `json:"password,omitempty"`
}

func UpdateCurrentUser(w http.ResponseWriter, r *http.Request) {
	var req updateCurrentUserRequest
	if !readJSONOrProblem(w, r, &req) {
		return
	}
	loginUsername := requestUsername(r)
	editMu.Lock()
	defer editMu.Unlock()

	if err := userManager.EditUserBaseInfo(auth.UserBaseInfo{
		Username: loginUsername,
		Email:    strings.TrimSpace(req.Email),
		Password: req.Password,
	}); err != nil {
		if errors.Is(err, auth.ErrUserNotFound) {
			writeProblem(w, http.StatusNotFound, errCodeNotFound, "user not found")
			return
		}
		slog.Error("Failed to update current user", "username", loginUsername, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to update profile")
		return
	}
	updated, err := userManager.GetUser(loginUsername)
	if err != nil {
		slog.Error("Failed to reload updated user", "username", loginUsername, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to reload profile")
		return
	}
	updated.Password = ""
	writeJSON(w, http.StatusOK, updated)
}

func ListUsers(w http.ResponseWriter, r *http.Request) {
	var condition, role = 1, auth.NormalUser
	if r.URL.Query().Get("application") == "true" {
		condition, role = 0, auth.DisabledUser
	}
	users, err := userManager.ListUsers(condition, role)
	if err != nil {
		slog.Error("Failed to list users", "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to list users")
		return
	}
	for i := range users {
		users[i].Password = ""
	}
	writeJSON(w, http.StatusOK, nonNilSlice(users))
}

func CreateUser(w http.ResponseWriter, r *http.Request) {
	var reqUser auth.User
	if !readJSONOrProblem(w, r, &reqUser) {
		return
	}
	reqUser.Username = strings.ToLower(strings.TrimSpace(reqUser.Username))
	reqUser.Email = strings.ToLower(strings.TrimSpace(reqUser.Email))
	if reqUser.Username == "" || reqUser.Password == "" {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "username and password are required")
		return
	}
	if reqUser.Role >= auth.SuperAdmin {
		writeProblem(w, http.StatusForbidden, errCodeForbidden, "cannot assign super admin role")
		return
	}
	if reqUser.Role < auth.DisabledUser {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid user role")
		return
	}

	editMu.Lock()
	defer editMu.Unlock()

	if err := userManager.AddUser(reqUser); err != nil {
		switch {
		case errors.Is(err, auth.ErrUserDuplicate):
			writeProblem(w, http.StatusConflict, errCodeUsernameExists, "username already exists")
		case errors.Is(err, auth.ErrUserEmpty):
			writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "username and password are required")
		default:
			slog.Error("Failed to create user", "username", reqUser.Username, "error", err)
			writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to create user")
		}
		return
	}
	reqUser.Password = ""
	writeJSON(w, http.StatusCreated, reqUser)
}

type updateUserRequest struct {
	Email      string `json:"email"`
	Password   string `json:"password,omitempty"`
	Role       int    `json:"role"`
	LiveCamera bool   `json:"live_camera"`
}

func UpdateUser(w http.ResponseWriter, r *http.Request) {
	targetUsername := strings.ToLower(strings.TrimSpace(r.PathValue("username")))
	if targetUsername == "" {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "username is required")
		return
	}
	var req updateUserRequest
	if !readJSONOrProblem(w, r, &req) {
		return
	}

	loginUsername := requestUsername(r)
	editMu.Lock()
	defer editMu.Unlock()

	if targetUsername == loginUsername {
		if err := userManager.EditUserBaseInfo(auth.UserBaseInfo{
			Username: loginUsername,
			Email:    strings.TrimSpace(req.Email),
			Password: req.Password,
		}); err != nil {
			slog.Error("Failed to edit user base info for self", "username", loginUsername, "error", err)
			writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to update user")
			return
		}
		updated, err := userManager.GetUser(loginUsername)
		if err != nil {
			writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to reload user")
			return
		}
		updated.Password = ""
		writeJSON(w, http.StatusOK, updated)
		return
	}

	if req.Role >= auth.SuperAdmin {
		writeProblem(w, http.StatusForbidden, errCodeForbidden, "cannot assign super admin role")
		return
	}
	if req.Role < auth.DisabledUser {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid user role")
		return
	}

	existing, err := userManager.GetUser(targetUsername)
	if err != nil {
		if errors.Is(err, auth.ErrUserNotFound) {
			writeProblem(w, http.StatusNotFound, errCodeNotFound, "user not found")
			return
		}
		slog.Error("Failed to get user for update", "username", targetUsername, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to load user")
		return
	}
	if existing.Role >= auth.SuperAdmin {
		writeProblem(w, http.StatusForbidden, errCodeForbidden, "cannot edit super admin")
		return
	}

	updatedUser := auth.User{
		UserBaseInfo: auth.UserBaseInfo{
			Username: targetUsername,
			Email:    strings.TrimSpace(req.Email),
			Password: req.Password,
		},
		UserAuthority: auth.UserAuthority{
			Role:       req.Role,
			LiveCamera: req.LiveCamera,
		},
	}
	if err = userManager.EditUser(updatedUser); err != nil {
		slog.Error("Failed to edit user", "username", targetUsername, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to update user")
		return
	}
	if req.Password != "" || existing.Role != req.Role {
		// 密码或角色变了：断开该用户的全部连接，让它们按新的身份重新建立。
		hub.DisconnectUser(targetUsername, connTypeAny)
		if existing.Role != req.Role {
			bumpConfigAndNotify()
		}
	}
	updatedUser.Password = ""
	writeJSON(w, http.StatusOK, updatedUser)
}

func DeleteUser(w http.ResponseWriter, r *http.Request) {
	username := strings.ToLower(strings.TrimSpace(r.PathValue("username")))
	if username == "" {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "username is required")
		return
	}
	user, err := userManager.GetUser(username)
	if err != nil {
		if errors.Is(err, auth.ErrUserNotFound) {
			writeProblem(w, http.StatusNotFound, errCodeNotFound, "user not found")
			return
		}
		slog.Error("Failed to get user for delete", "username", username, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to load user")
		return
	}
	if user.Role >= auth.SuperAdmin {
		writeProblem(w, http.StatusForbidden, errCodeForbidden, "cannot delete super admin")
		return
	}
	if err = userManager.DelUser(username); err != nil {
		slog.Error("Failed to delete user", "username", username, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to delete user")
		return
	}
	hub.DisconnectUser(username, connTypeAny)
	bumpConfigAndNotify()
	go mailDelUser(user.Username, user.Email)
	w.WriteHeader(http.StatusNoContent)
}

type usernamesRequest struct {
	Usernames []string `json:"usernames"`
}

func BatchDeleteUsers(w http.ResponseWriter, r *http.Request) {
	var req usernamesRequest
	if !readJSONOrProblem(w, r, &req) {
		return
	}
	if len(req.Usernames) == 0 {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "usernames must not be empty")
		return
	}
	for _, raw := range req.Usernames {
		username := strings.ToLower(strings.TrimSpace(raw))
		if username == "" {
			continue
		}
		user, err := userManager.GetUser(username)
		if err != nil {
			if errors.Is(err, auth.ErrUserNotFound) {
				continue
			}
			slog.Error("Failed to get user for batch delete", "username", username, "error", err)
			writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to load user")
			return
		}
		if user.Role <= auth.Admin {
			if err = userManager.DelUser(username); err != nil {
				slog.Error("Failed to delete user", "username", username, "error", err)
				writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to delete user")
				return
			}
			hub.DisconnectUser(username, connTypeAny)
			bumpConfigAndNotify()
			go mailDelUser(user.Username, user.Email)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func ApproveApplications(w http.ResponseWriter, r *http.Request) {
	var req usernamesRequest
	if !readJSONOrProblem(w, r, &req) {
		return
	}
	if len(req.Usernames) == 0 {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "usernames must not be empty")
		return
	}
	editMu.Lock()
	defer editMu.Unlock()
	for _, raw := range req.Usernames {
		username := strings.ToLower(strings.TrimSpace(raw))
		if username == "" {
			continue
		}
		user, err := userManager.GetUser(username)
		if err != nil {
			if errors.Is(err, auth.ErrUserNotFound) {
				continue
			}
			slog.Error("Failed to get user for application approval", "username", username, "error", err)
			writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to load user")
			return
		}
		if user.Role == auth.DisabledUser {
			user.Role = auth.NormalUser
			if err = userManager.EditUser(user); err != nil {
				slog.Error("Failed to approve user application", "username", username, "error", err)
				writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to approve application")
				return
			}
			approved := user
			go func() {
				if err := SendMail([]string{approved.Email}, "Account application is successful"); err != nil {
					slog.Warn("Failed to send application success email", "username", approved.Username, "error", err)
				}
			}()
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func ListPermissions(w http.ResponseWriter, r *http.Request) {
	var (
		err      error
		username string
		role     = requestRole(r)
	)
	if role >= auth.Admin {
		username = r.URL.Query().Get("username")
	} else {
		username = requestUsername(r)
	}

	permissions := make(common.UUIDStringsMap)
	if role >= auth.Admin && username == "" {
		items, err := db.GetItems(uuid.Nil)
		if err != nil {
			slog.Error("Failed to get all items for admin permissions", "error", err)
			writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to load permissions")
			return
		}
		for _, item := range items {
			permissions[item.StationId] = append(permissions[item.StationId], item.Name)
		}
	} else {
		permissions, err = authorization.GetPermissions(username)
		if err != nil {
			slog.Error("Failed to get user permissions", "username", username, "error", err)
			writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to load permissions")
			return
		}
	}
	writeJSON(w, http.StatusOK, nonNilMap(permissions))
}

type updatePermissionsRequest struct {
	Scopes common.UUIDStringsMap `json:"scopes"`
}

func UpdatePermissions(w http.ResponseWriter, r *http.Request) {
	username := strings.ToLower(strings.TrimSpace(r.PathValue("username")))
	if username == "" {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "username is required")
		return
	}
	var req updatePermissionsRequest
	if !readJSONOrProblem(w, r, &req) {
		return
	}
	// "scopes" 缺省或为 null 表示"没有任何权限"。必须归一化成空表：
	// hub.UpdatePermissions 把 nil 解释为"不限制"（管理员语义），直接传 nil 会让
	// 权限被清空的用户在已打开的连接上继续收到全部数据。
	if req.Scopes == nil {
		req.Scopes = common.UUIDStringsMap{}
	}

	editMu.Lock()
	defer editMu.Unlock()

	dstUser, err := userManager.GetUser(username)
	if err != nil {
		if errors.Is(err, auth.ErrUserNotFound) {
			writeProblem(w, http.StatusNotFound, errCodeNotFound, "user not found")
			return
		}
		slog.Error("Failed to get user for permission edit", "username", username, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to load user")
		return
	}
	if dstUser.Role >= auth.Admin {
		writeProblem(w, http.StatusForbidden, errCodeForbidden, "cannot edit administrator permissions")
		return
	}
	if err = authorization.EditPermission(username, req.Scopes); err != nil {
		slog.Error("Failed to edit user permissions", "username", username, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to update permissions")
		return
	}
	hub.UpdatePermissions(username, req.Scopes)
	bumpConfigAndNotify()
	writeJSON(w, http.StatusOK, req.Scopes)
}

type upstreamResponse struct {
	Id       int    `json:"id"`
	Username string `json:"username"`
	Url      string `json:"url"`
}

func toUpstreamResponse(u db.Upstream) upstreamResponse {
	return upstreamResponse{
		Id:       u.Id,
		Username: u.Username,
		Url:      u.Url,
	}
}

type upstreamRequest struct {
	Username string `json:"username"`
	Password string `json:"password,omitempty"`
	Url      string `json:"url"`
}

// ListUpstreams 列出上游配置。密码永不返回：它是本服务器在别的服务器上的账号凭据。
func ListUpstreams(w http.ResponseWriter, _ *http.Request) {
	upstreams, err := db.GetUpstreams()
	if err != nil {
		slog.Error("Failed to get upstreams list", "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to list upstreams")
		return
	}
	resp := make([]upstreamResponse, 0, len(upstreams))
	for _, u := range upstreams {
		resp = append(resp, toUpstreamResponse(u))
	}
	writeJSON(w, http.StatusOK, resp)
}

func CreateUpstream(w http.ResponseWriter, r *http.Request) {
	var req upstreamRequest
	if !readJSONOrProblem(w, r, &req) {
		return
	}
	req.Url = strings.TrimSpace(req.Url)
	req.Username = strings.TrimSpace(req.Username)
	if req.Url == "" || req.Username == "" || req.Password == "" {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "url, username, and password are required")
		return
	}
	upstream := db.Upstream{
		Username: req.Username,
		Password: req.Password,
		Url:      req.Url,
	}
	editMu.Lock()
	defer editMu.Unlock()
	if err := db.EditUpstream(&upstream); err != nil {
		slog.Error("Failed to create upstream", "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to create upstream")
		return
	}
	startSync(serverLifecycle, upstream)
	writeJSON(w, http.StatusCreated, toUpstreamResponse(upstream))
}

// UpdateUpstream 修改上游。密码留空表示沿用已保存的密码。
func UpdateUpstream(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id <= 0 {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid upstream id")
		return
	}
	var req upstreamRequest
	if !readJSONOrProblem(w, r, &req) {
		return
	}
	req.Url = strings.TrimSpace(req.Url)
	req.Username = strings.TrimSpace(req.Username)
	if req.Url == "" || req.Username == "" {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "url and username are required")
		return
	}
	upstream := db.Upstream{
		Id:       id,
		Username: req.Username,
		Password: req.Password,
		Url:      req.Url,
	}
	editMu.Lock()
	defer editMu.Unlock()
	if err := db.EditUpstream(&upstream); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeProblem(w, http.StatusNotFound, errCodeNotFound, "upstream not found")
			return
		}
		slog.Error("Failed to update upstream", "upstream_id", id, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to update upstream")
		return
	}
	if value, ok := recvConnections.Load(upstream.Id); ok {
		value.(*upstreamSyncState).cancel()
	}
	startSync(serverLifecycle, upstream)
	writeJSON(w, http.StatusOK, toUpstreamResponse(upstream))
}

func DeleteUpstream(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id <= 0 {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid upstream id")
		return
	}

	editMu.Lock()
	defer editMu.Unlock()
	stationIds, err := db.DelUpstream(id)
	if err != nil {
		slog.Error("Failed to delete upstream", "upstream_id", id, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to delete upstream")
		return
	}
	for _, stationId := range stationIds {
		hub.Publish(BrokerConfig, SendMsgStruct{Type: kMsgDelUpstreamStation, Body: stationId}, nil)
	}
	bumpConfigAndNotify()
	if value, ok := recvConnections.LoadAndDelete(id); ok {
		value.(*upstreamSyncState).cancel()
	}
	w.WriteHeader(http.StatusNoContent)
}
