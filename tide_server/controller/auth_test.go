package controller

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"tide/internal/common"
	"tide/tide_server/auth"
	"tide/tide_server/db"
	"tide/tide_server/test"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type loginTokenResponse struct {
	AccessToken string `json:"access_token"`
}

func requireProblem(t *testing.T, w *httptest.ResponseRecorder, wantStatus int, wantCode string) ProblemDetail {
	t.Helper()
	require.Equal(t, wantStatus, w.Code)
	require.True(t, strings.HasPrefix(w.Header().Get("Content-Type"), "application/problem+json"),
		"expected application/problem+json, got %q", w.Header().Get("Content-Type"))
	var prob ProblemDetail
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &prob))
	require.Equal(t, wantStatus, prob.Status)
	require.Equal(t, http.StatusText(wantStatus), prob.Title)
	if wantCode != "" {
		require.Equal(t, wantCode, prob.Code)
	}
	return prob
}

func TestWebapi(t *testing.T) {
	truncateDB(t)
	_ = userManager.DelUser(user01.Username)

	var items []db.Item
	t.Run("register", func(t *testing.T) {
		w := doJSON(t, http.MethodPost, "/auth/register", "", user01.UserBaseInfo)
		require.Equal(t, http.StatusCreated, w.Code)
		var created auth.User
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &created))
		require.Equal(t, user01.Username, created.Username)
		require.Equal(t, auth.DisabledUser, created.Role)
		require.Empty(t, created.Password)
	})

	t.Run("login_superAdmin", func(t *testing.T) {
		code, token := login(t, test.AdminUsername, test.AdminPassword)
		require.Equal(t, http.StatusOK, code)
		require.NotEmpty(t, token)

		// Empty station list must serialize as [] rather than null.
		t.Run("listStations_emptyArray", func(t *testing.T) {
			w := doJSON(t, http.MethodGet, "/stations", token, nil)
			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, "[]", strings.TrimSpace(w.Body.String()))
		})

		t.Run("createStation", func(t *testing.T) {
			w := doJSON(t, http.MethodPost, "/stations", token, stationWriteRequest{
				Identifier: station1.Identifier,
				Name:       station1.Name,
			})
			require.Equal(t, http.StatusCreated, w.Code)
			var created db.Station
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &created))
			require.NotEqual(t, uuid.Nil, created.Id)
			require.Equal(t, station1.Identifier, created.Identifier)
			require.Equal(t, station1.Name, created.Name)
			station1 = created
		})

		t.Run("createStation_duplicateIdentifier", func(t *testing.T) {
			w := doJSON(t, http.MethodPost, "/stations", token, stationWriteRequest{
				Identifier: station1.Identifier,
				Name:       "dup",
			})
			requireProblem(t, w, http.StatusConflict, errCodeStationIdentifierExists)
		})

		t.Run("updateStation", func(t *testing.T) {
			w := doJSON(t, http.MethodPut, "/stations/"+station1.Id.String(), token, stationWriteRequest{
				Identifier: station1.Identifier,
				Name:       station1.Name,
			})
			require.Equal(t, http.StatusOK, w.Code)
			var updated db.Station
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &updated))
			require.Equal(t, station1.Id, updated.Id)
		})

		t.Run("listStations", func(t *testing.T) {
			w := doJSON(t, http.MethodGet, "/stations", token, nil)
			require.Equal(t, http.StatusOK, w.Code)
			var data []db.Station
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &data))
			require.Len(t, data, 1)
			station1 = data[0]
		})

		t.Run("deleteStation", func(t *testing.T) {
			w := doJSON(t, http.MethodDelete, "/stations/"+station1.Id.String(), token, nil)
			require.Equal(t, http.StatusNoContent, w.Code)
			require.Empty(t, w.Body.String())
		})

		t.Run("recreateStation", func(t *testing.T) {
			w := doJSON(t, http.MethodPost, "/stations", token, stationWriteRequest{
				Identifier: station1.Identifier,
				Name:       station1.Name,
			})
			require.Equal(t, http.StatusCreated, w.Code)
			var recreated db.Station
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &recreated))
			require.Equal(t, station1.Id, recreated.Id)
			station1 = recreated
		})

		t.Run("station_conn", func(t *testing.T) {
			conn1, conn2 := net.Pipe() // conn1: station client, conn2: station server
			go func() {
				mockStationClient(t, conn1, station1Info)
				_ = conn1.Close()
			}()
			defer func() { _ = conn2.Close() }()
			handleStationConnStream1(conn2, nil)
		})

		t.Run("listDevices", func(t *testing.T) {
			w := doJSON(t, http.MethodGet, "/devices", token, nil)
			require.Equal(t, http.StatusOK, w.Code)
			var data []db.Device
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &data))
			require.Len(t, data, len(station1Info.Devices))
		})

		t.Run("listItems", func(t *testing.T) {
			w := doJSON(t, http.MethodGet, "/items?station_id="+station1.Id.String(), token, nil)
			require.Equal(t, http.StatusOK, w.Code)
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &items))
			require.Len(t, items, 2)
		})

		var createdRecord db.DeviceRecord
		t.Run("createAndUpdateDeviceRecord", func(t *testing.T) {
			w := doJSON(t, http.MethodPost, "/device-records", token, createDeviceRecordRequest{
				StationId:  station1.Id,
				DeviceName: "device1",
				Record:     "some describe",
			})
			require.Equal(t, http.StatusCreated, w.Code)
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &createdRecord))
			require.NotEqual(t, uuid.Nil, createdRecord.Id)
			require.Equal(t, "some describe", createdRecord.Record)
			require.Equal(t, 1, createdRecord.Version)

			w = doJSON(t, http.MethodPut, "/device-records/"+createdRecord.Id.String(), token, updateDeviceRecordRequest{
				Record: "updated describe",
			})
			require.Equal(t, http.StatusOK, w.Code)
			var updated db.DeviceRecord
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &updated))
			require.Equal(t, createdRecord.Id, updated.Id)
			require.Equal(t, station1.Id, updated.StationId)
			require.Equal(t, "device1", updated.DeviceName)
			require.Equal(t, "updated describe", updated.Record)
			require.Equal(t, 2, updated.Version)
		})

		t.Run("listDeviceRecords", func(t *testing.T) {
			w := doJSON(t, http.MethodGet, "/device-records", token, nil)
			require.Equal(t, http.StatusOK, w.Code)
			var data []db.DeviceRecord
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &data))
			require.Len(t, data, 1)
		})

		t.Run("approveApplications", func(t *testing.T) {
			w := doJSON(t, http.MethodPost, "/users/applications/approve", token, usernamesRequest{
				Usernames: []string{user01.Username},
			})
			require.Equal(t, http.StatusNoContent, w.Code)
		})

		t.Run("listPendingApplications_emptyArray", func(t *testing.T) {
			w := doJSON(t, http.MethodGet, "/users?application=true", token, nil)
			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, "[]", strings.TrimSpace(w.Body.String()))
		})

		t.Run("updateUser_by_superAdmin", func(t *testing.T) {
			w := doJSON(t, http.MethodPut, "/users/"+user01.Username, token, updateUserRequest{
				Email:      user01.Email,
				Role:       auth.NormalUser,
				LiveCamera: true,
			})
			require.Equal(t, http.StatusOK, w.Code)
			var updated auth.User
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &updated))
			require.True(t, updated.LiveCamera)
		})

		t.Run("updatePermissions", func(t *testing.T) {
			w := doJSON(t, http.MethodPut, "/permissions/"+user01.Username, token, updatePermissionsRequest{
				Scopes: common.UUIDStringsMap{station1.Id: {items[0].Name}},
			})
			require.Equal(t, http.StatusOK, w.Code)
			var scopes common.UUIDStringsMap
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &scopes))
			require.Equal(t, []string{items[0].Name}, scopes[station1.Id])
		})
	})

	t.Run("login_user01", func(t *testing.T) {
		code, token := login(t, user01.Username, user01.Password)
		require.Equal(t, http.StatusOK, code)

		t.Run("updateCurrentUser", func(t *testing.T) {
			w := doJSON(t, http.MethodPut, "/auth/me", token, updateCurrentUserRequest{
				Email: "user01@example.com",
			})
			require.Equal(t, http.StatusOK, w.Code)
			var updated auth.User
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &updated))
			require.Equal(t, "user01@example.com", updated.Email)
		})

		t.Run("listPermissions", func(t *testing.T) {
			w := doJSON(t, http.MethodGet, "/permissions", token, nil)
			require.Equal(t, http.StatusOK, w.Code)
			var data common.UUIDStringsMap
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &data))
			require.Len(t, data, 1)
		})

		t.Run("websocket", func(t *testing.T) {
			t.Run("data", func(t *testing.T) {
				header := make(http.Header)
				header.Set("Cookie", "token="+token)
				wsURL := "ws" + strings.TrimPrefix(testServer.URL, "http")
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				ws, _, err := websocket.Dial(ctx, wsURL+"/ws/data", &websocket.DialOptions{
					HTTPHeader: header,
				})
				require.NoError(t, err)
				defer ws.CloseNow()

				err = wsjson.Write(ctx, ws, common.UUIDStringsMap{station1.Id: {items[0].Name}})
				require.NoError(t, err)

				stationItem := common.StationItemStruct{StationId: station1.Id, ItemName: items[0].Name}
				tmpData := forwardDataStruct{
					StationItemStruct: stationItem,
					DataTimeStruct:    common.DataTimeStruct{Value: 0, Millisecond: 0},
				}
				done := make(chan struct{})
				defer close(done)
				go func() {
					ticker := time.NewTicker(50 * time.Millisecond)
					defer ticker.Stop()
					for {
						select {
						case <-done:
							return
						case <-ctx.Done():
							return
						case <-ticker.C:
							hub.Publish(BrokerData, tmpData, stationItem)
						}
					}
				}()
				hub.Publish(BrokerData, tmpData, stationItem)

				var data forwardDataStruct
				err = wsjson.Read(ctx, ws, &data)
				require.NoError(t, err)

				assert.Equal(t, tmpData, data)
			})

			t.Run("global", func(t *testing.T) {
				header := make(http.Header)
				header.Set("Cookie", "token="+token)
				wsURL := "ws" + strings.TrimPrefix(testServer.URL, "http") + "/ws/global"
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				ws, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
					HTTPHeader: header,
				})
				require.NoError(t, err)
				defer ws.CloseNow()

				want := SendMsgStruct{
					Type: kMsgStatusEvent,
					Body: StatusEventBody{
						Seq:        1,
						StationId:  station1.Id,
						Identifier: station1.Identifier,
						Status:     common.Normal,
						ChangedAt:  1234,
					},
				}
				done := make(chan struct{})
				defer close(done)
				go func() {
					ticker := time.NewTicker(50 * time.Millisecond)
					defer ticker.Stop()
					for {
						select {
						case <-done:
							return
						case <-ctx.Done():
							return
						case <-ticker.C:
							hub.Publish(BrokerStatusEvent, want, nil)
						}
					}
				}()
				hub.Publish(BrokerStatusEvent, want, nil)

				var msg SendMsgStruct
				err = wsjson.Read(ctx, ws, &msg)
				require.NoError(t, err)

				assert.Equal(t, kMsgStatusEvent, msg.Type)
				assert.Equal(t, station1.Identifier, msg.Body.(map[string]any)["identifier"])
			})

			t.Run("statusEventsAndDataHistoryByItemID", func(t *testing.T) {
				w := doJSON(t, http.MethodGet, "/status/events?station_id="+station1.Id.String(), token, nil)
				require.Equal(t, http.StatusOK, w.Code)
				var page db.StatusEventPage
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
				for _, ev := range page.Items {
					if ev.ItemName != "" {
						require.Equal(t, items[0].Name, ev.ItemName)
					}
				}

				// user01 is denied status intervals for items[1] (403 RFC 9457) and allowed for items[0].
				w = doJSON(t, http.MethodGet, "/status/intervals?station_id="+station1.Id.String()+"&item_name="+items[1].Name, token, nil)
				requireProblem(t, w, http.StatusForbidden, errCodeForbidden)
				w = doJSON(t, http.MethodGet, "/status/intervals?station_id="+station1.Id.String()+"&item_name="+items[0].Name, token, nil)
				require.Equal(t, http.StatusOK, w.Code)

				// /data/history supports item_id and station_id+item_name alongside 403 permission checks.
				w = doJSON(t, http.MethodGet, "/data/history?item_id="+strconv.Itoa(items[1].Id)+"&start=0&end=100", token, nil)
				requireProblem(t, w, http.StatusForbidden, errCodeForbidden)
				w = doJSON(t, http.MethodGet, "/data/history?station_id="+station1.Id.String()+"&item_name="+items[1].Name+"&start=0&end=100", token, nil)
				requireProblem(t, w, http.StatusForbidden, errCodeForbidden)
				w = doJSON(t, http.MethodGet, "/data/history?item_id="+strconv.Itoa(items[0].Id)+"&start=0&end=100", token, nil)
				require.Equal(t, http.StatusOK, w.Code)
				var pts []common.DataTimeStruct
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &pts))
				require.NotEmpty(t, pts)

				// Empty history window must serialize as [] rather than null.
				w = doJSON(t, http.MethodGet, "/data/history?item_id="+strconv.Itoa(items[0].Id)+"&start=50&end=100", token, nil)
				require.Equal(t, http.StatusOK, w.Code)
				require.Equal(t, "[]", strings.TrimSpace(w.Body.String()))

				// Camera snapshots (both REST and relay-compat paths) return 403 RFC 9457 when denied.
				w = doJSON(t, http.MethodGet, "/stations/"+station1.Id.String()+"/cameras/camera1/snapshots", token, nil)
				requireProblem(t, w, http.StatusForbidden, errCodeForbidden)
				w = doJSON(t, http.MethodGet, "/cameraLatestSnapshot?station_id="+station1.Id.String()+"&name=camera1", token, nil)
				requireProblem(t, w, http.StatusForbidden, errCodeForbidden)
			})
		})
	})

	t.Run("legacyFormLoginCompat", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, loginPath, strings.NewReader("username="+test.AdminUsername+"&password="+test.AdminPassword))
		require.NoError(t, err)
		addPostFormContentHeader(req)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		var resp loginTokenResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.NotEmpty(t, resp.AccessToken)
	})
}
