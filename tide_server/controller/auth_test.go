package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"tide/internal/common"
	"tide/tide_server/auth"
	"tide/tide_server/db"
	"tide/tide_server/test"
	"time"
)

type loginTokenResponse struct {
	AccessToken string `json:"access_token"`
}

func TestWebapi(t *testing.T) {
	truncateDB(t)

	var items []db.Item
	t.Run("applyAccount", func(t *testing.T) {
		b, _ := json.Marshal(user01.UserBaseInfo)
		req, _ := http.NewRequest(http.MethodPost, "/applyAccount", bytes.NewReader(b))
		addJsonContentHeader(req)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		assert.Equal(t, 200, w.Code)
		assert.Equal(t, "ok", w.Body.String())
	})

	t.Run("login_superAdmin", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, loginPath, strings.NewReader("username="+test.AdminUsername+"&password="+test.AdminPassword))
		addPostFormContentHeader(req)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, 200, w.Code)

		var jwt loginTokenResponse
		err := json.Unmarshal(w.Body.Bytes(), &jwt)
		require.NoError(t, err)

		token := jwt.AccessToken

		t.Run("createStation", func(t *testing.T) {
			b, _ := json.Marshal(db.Station{Identifier: station1.Identifier, Name: station1.Name})
			req, _ := http.NewRequest(http.MethodPost, "/editStation", bytes.NewReader(b))
			addJsonContentHeader(req)
			addAuthorization(req, token)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			assert.Equal(t, 200, w.Code)
			assert.Equal(t, "ok", w.Body.String())
		})

		t.Run("listStation", func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, "/listStation", nil)
			addAuthorization(req, token)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			assert.Equal(t, 200, w.Code)
			var data []db.Station
			err := json.Unmarshal(w.Body.Bytes(), &data)
			assert.NoError(t, err)
			assert.Equal(t, 1, len(data))
			station1 = data[0]
		})

		t.Run("delStation", func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodPost, "/delStation", strings.NewReader(`id=`+station1.Id.String()))
			addPostFormContentHeader(req)
			addAuthorization(req, token)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			require.Equal(t, 200, w.Code)
			require.Equal(t, "ok", w.Body.String())
		})

		t.Run("recreateStation", func(t *testing.T) {
			tmpStation1 := station1
			tmpStation1.Id = uuid.Nil // to create
			b, _ := json.Marshal(tmpStation1)
			req, _ := http.NewRequest(http.MethodPost, "/editStation", bytes.NewReader(b))
			addJsonContentHeader(req)
			addAuthorization(req, token)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			assert.Equal(t, 200, w.Code)
			assert.Equal(t, "ok", w.Body.String())
		})

		t.Run("station_conn", func(t *testing.T) {
			conn1, conn2 := net.Pipe() // conn1: station client, conn2:station server
			go func() {
				mockStationClient(t, conn1, station1Info)
				_ = conn1.Close()
			}()
			defer func() { _ = conn2.Close() }()
			handleStationConnStream1(conn2, nil)
		})

		t.Run("listDevice", func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, "/listDevice", nil)
			addAuthorization(req, token)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			assert.Equal(t, 200, w.Code)
			var data []db.Device
			err := json.Unmarshal(w.Body.Bytes(), &data)
			assert.NoError(t, err)
			assert.Equal(t, len(station1Info.Devices), len(data))
		})

		t.Run("listItem", func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, "/listItem?station_id="+station1.Id.String(), nil)
			addAuthorization(req, token)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			assert.Equal(t, 200, w.Code)

			err := json.Unmarshal(w.Body.Bytes(), &items)
			require.NoError(t, err)
			assert.Equal(t, 2, len(items))
		})

		record := db.DeviceRecord{
			Id:         uuid.Nil,
			StationId:  station1.Id,
			DeviceName: "device1",
			Record:     "some describe",
		}
		t.Run("editDeviceRecord", func(t *testing.T) {
			b, _ := json.Marshal(record)
			req, _ := http.NewRequest(http.MethodPost, "/editDeviceRecord", bytes.NewReader(b))
			addJsonContentHeader(req)
			addAuthorization(req, token)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			assert.Equal(t, 200, w.Code)
			assert.Equal(t, "ok", w.Body.String())
		})

		t.Run("listDeviceRecord", func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, "/listDeviceRecord", nil)
			addAuthorization(req, token)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			assert.Equal(t, 200, w.Code)
			var data []db.DeviceRecord
			err := json.Unmarshal(w.Body.Bytes(), &data)
			require.NoError(t, err)
			assert.Equal(t, 1, len(data))
		})

		t.Run("passApplication", func(t *testing.T) {
			b, _ := json.Marshal([]string{user01.Username})
			req, _ := http.NewRequest(http.MethodPost, "/passApplication", bytes.NewReader(b))
			addAuthorization(req, token)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			assert.Equal(t, 200, w.Code)
			require.Equal(t, "ok", w.Body.String())
		})

		t.Run("listUser", func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, "/listUser?application=true", nil)
			addAuthorization(req, token)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			assert.Equal(t, 200, w.Code)
			var data []auth.User
			err := json.Unmarshal(w.Body.Bytes(), &data)
			require.NoError(t, err)
			require.Equal(t, 0, len(data))
		})

		t.Run("editUser_by_superAdmin", func(t *testing.T) {
			user01.LiveCamera = true
			b, _ := json.Marshal(user01)
			req, _ := http.NewRequest(http.MethodPost, "/editUser", bytes.NewReader(b))
			addJsonContentHeader(req)
			addAuthorization(req, token)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			assert.Equal(t, 200, w.Code)
			assert.Equal(t, "ok", w.Body.String())
		})

		t.Run("editPermission", func(t *testing.T) {
			b, _ := json.Marshal(editPermissionStruct{
				Username: user01.Username, Permissions: map[uuid.UUID][]string{station1.Id: {items[0].Name}}})
			req, _ := http.NewRequest(http.MethodPost, "/editPermission", bytes.NewReader(b))
			addJsonContentHeader(req)
			addAuthorization(req, token)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			assert.Equal(t, 200, w.Code)
			assert.Equal(t, "ok", w.Body.String())
		})

	})

	t.Run("login_user01", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, loginPath, strings.NewReader("username="+user01.Username+"&password="+user01.Password))
		addPostFormContentHeader(req)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, 200, w.Code)

		var jwt loginTokenResponse
		err := json.Unmarshal(w.Body.Bytes(), &jwt)
		require.NoError(t, err)

		token := jwt.AccessToken

		t.Run("editUser_by_user01", func(t *testing.T) {
			user01.Email = "user01@example.com"
			b, _ := json.Marshal(user01)
			req, _ := http.NewRequest(http.MethodPost, "/editUser", bytes.NewReader(b))
			addJsonContentHeader(req)
			addAuthorization(req, token)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			assert.Equal(t, 200, w.Code)
			assert.Equal(t, "ok", w.Body.String())
		})

		t.Run("listPermission", func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, "/listPermission", nil)
			addAuthorization(req, token)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			assert.Equal(t, 200, w.Code)
			var data common.UUIDStringsMap
			err := json.Unmarshal(w.Body.Bytes(), &data)
			require.NoError(t, err)
			require.Equal(t, 1, len(data))
		})

		t.Run("websocket", func(t *testing.T) {
			t.Run("data", func(t *testing.T) {
				var header = make(http.Header)
				header.Set("Cookie", "token="+token)
				url := "ws" + strings.TrimPrefix(testServer.URL, "http")
				t.Log(url)
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				ws, _, err := websocket.Dial(ctx, url+"/ws/data", &websocket.DialOptions{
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
				var header = make(http.Header)
				header.Set("Cookie", "token="+token)
				url := "ws" + strings.TrimPrefix(testServer.URL, "http") + "/ws/global"
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				ws, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{
					HTTPHeader: header,
				})
				require.NoError(t, err)
				defer ws.CloseNow()

				// /ws/global pushes unified BrokerStatusEvent messages; subscribing happens server side.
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
				w := doJSON(t, http.MethodGet, "/statusEvents?station_id="+station1.Id.String(), token, nil)
				require.Equal(t, http.StatusOK, w.Code)
				var page db.StatusEventPage
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
				// user01 only has permission for items[0], plus station-level events.
				for _, ev := range page.Items {
					if ev.ItemName != "" {
						require.Equal(t, items[0].Name, ev.ItemName)
					}
				}

				// user01 is denied status intervals for items[1] and allowed for items[0].
				w = doJSON(t, http.MethodGet, "/statusIntervals?station_id="+station1.Id.String()+"&item_name="+items[1].Name, token, nil)
				require.Equal(t, http.StatusUnauthorized, w.Code)
				w = doJSON(t, http.MethodGet, "/statusIntervals?station_id="+station1.Id.String()+"&item_name="+items[0].Name, token, nil)
				require.Equal(t, http.StatusOK, w.Code)

				// /dataHistory supports item_id alongside permission checks.
				w = doJSON(t, http.MethodGet, "/dataHistory?item_id="+strconv.Itoa(items[1].Id)+"&start=0&end=100", token, nil)
				require.Equal(t, http.StatusUnauthorized, w.Code)
				w = doJSON(t, http.MethodGet, "/dataHistory?item_id="+strconv.Itoa(items[0].Id)+"&start=0&end=100", token, nil)
				require.Equal(t, http.StatusOK, w.Code)
			})
		})
	})
}
