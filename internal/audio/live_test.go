package audio

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestLiveVoiceStoresOnlyPrivateConfigAndExchangesWebRTC(t *testing.T) {
	dir := t.TempDir()
	voice, err := NewLiveVoice(dir)
	if err != nil {
		t.Fatal(err)
	}
	key := "sk-twarm-fixture-key-for-live-voice"
	models := []string{"gpt-live-1.1", "gpt-live-1"}
	var callRequests int
	voice.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.openai.com" || r.Header.Get("Authorization") != "Bearer "+key {
			t.Fatal("request did not authenticate to the configured provider")
		}
		status := http.StatusOK
		var result string
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
			result = `{"data":[{"id":"gpt-live-1"},{"id":"gpt-live-transcribe"},{"id":"gpt-live-1.1"}]}`
		case r.Method == http.MethodPost && r.URL.Path == "/v1/live/sessions":
			callRequests++
			var payload struct {
				Transport map[string]string
				Session   struct {
					Model            string
					Store            *bool
					SafetyIdentifier string `json:"safety_identifier"`
					Delegation       struct {
						Responses struct {
							Tools []struct{ Name string }
						}
					}
				}
			}
			err := json.NewDecoder(r.Body).Decode(&payload)
			if err != nil || payload.Session.Model != "gpt-live-1.1" || payload.Session.Store == nil || *payload.Session.Store ||
				payload.Session.SafetyIdentifier != "hashed-owner" || payload.Transport["sdp"] != "v=0\r\n" || payload.Transport["type"] != "webrtc" {
				t.Fatalf("invalid WebRTC configuration: %+v, %v", payload, err)
			}
			tools := payload.Session.Delegation.Responses.Tools
			if callRequests == 1 && (len(tools) != 1 || tools[0].Name != liveTool) {
				t.Fatal("the default call exposed tools other than coding delegation")
			}
			if callRequests == 2 && (len(tools) != 2 || tools[1].Name != "read_coding_session_history") {
				t.Fatal("the opted-in call did not expose history lookup")
			}
			status = http.StatusCreated
			result = `{"session":{"id":"live_fixture"},"transport":{"type":"webrtc","sdp":"v=0\r\n"}}`
		default:
			t.Fatalf("unexpected endpoint: %s %s", r.Method, r.URL.Path)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(result))}, nil
	})
	if _, err := voice.Start(t.Context(), "v=0\r\n", "hashed-owner"); err != ErrLiveDisabled {
		t.Fatalf("a disabled call should be rejected, got %v", err)
	}
	got, err := voice.Update(t.Context(), LiveSettingsUpdate{Enabled: true, Model: models[0], APIKey: key})
	if err != nil || !got.KeySaved || got.HistoryEnabled || !reflect.DeepEqual(got.Models, models) {
		t.Fatalf("invalid model settings: %+v, %v", got, err)
	}
	encoded, err := json.Marshal(got)
	if err != nil || strings.Contains(string(encoded), key) {
		t.Fatal("the public settings must exclude the API key")
	}
	info, err := os.Stat(voice.path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("settings file mode = %o, want 0600", info.Mode().Perm())
	}
	reopened, err := NewLiveVoice(dir)
	if err != nil || !reflect.DeepEqual(reopened.Settings(), got) {
		t.Fatal("saved settings did not survive reopening")
	}
	call, err := voice.Start(t.Context(), "v=0\r\n", "hashed-owner")
	if err != nil || call.ID != "live_fixture" || call.SDP != "v=0\r\n" || call.Model != models[0] || call.HistoryEnabled || callRequests != 1 {
		t.Fatalf("invalid call answer: %+v, %v", call, err)
	}
	optIn := true
	got, err = voice.Update(t.Context(), LiveSettingsUpdate{Enabled: true, HistoryEnabled: &optIn})
	if err != nil || !got.HistoryEnabled {
		t.Fatalf("history opt-in was not saved: %+v, %v", got, err)
	}
	call, err = voice.Start(t.Context(), "v=0\r\n", "hashed-owner")
	if err != nil || !call.HistoryEnabled || callRequests != 2 {
		t.Fatalf("the opted-in call could not read history: %+v, %v", call, err)
	}
}
