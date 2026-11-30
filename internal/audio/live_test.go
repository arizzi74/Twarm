package audio

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"reflect"
	"slices"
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
	delegationModels := []string{"gpt-6-luna", "gpt-5.4-mini"}
	wantDelegation := delegationModels[0]
	var callRequests int
	voice.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.openai.com" || r.Header.Get("Authorization") != "Bearer "+key {
			t.Fatal("request did not authenticate to the configured provider")
		}
		status := http.StatusOK
		var result string
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
			result = `{"data":[{"id":"gpt-live-1"},{"id":"gpt-live-transcribe"},{"id":"gpt-live-1.1"},{"id":"gpt-5.4-mini"},{"id":"gpt-6-luna"},{"id":"gpt-6.2-astra"}]}`
		case r.Method == http.MethodPost && r.URL.Path == "/v1/live/sessions":
			callRequests++
			var payload struct {
				Transport map[string]string
				Session   struct {
					Model            string
					Store            *bool
					Instructions     string
					SafetyIdentifier string `json:"safety_identifier"`
					Delegation       struct {
						Responses struct {
							Model        string
							Instructions string
							Reasoning    struct{ Effort string }
							Tools        []struct{ Name string }
						}
					}
					Client struct {
						DataChannel struct {
							Events []string `json:"allowed_client_events"`
						} `json:"data_channel"`
					}
				}
			}
			err := json.NewDecoder(r.Body).Decode(&payload)
			if err != nil || payload.Session.Model != "gpt-live-1.1" || payload.Session.Store == nil || *payload.Session.Store ||
				payload.Session.SafetyIdentifier != "hashed-owner" || payload.Transport["sdp"] != "v=0\r\n" || payload.Transport["type"] != "webrtc" {
				t.Fatalf("invalid WebRTC configuration: %+v, %v", payload, err)
			}
			tools := payload.Session.Delegation.Responses.Tools
			if backend := payload.Session.Delegation.Responses; backend.Model != wantDelegation || backend.Reasoning.Effort != "medium" {
				t.Fatalf("unexpected delegation model or effort: %q / %q", backend.Model, backend.Reasoning.Effort)
			}
			if !strings.Contains(payload.Session.Instructions, "as a steer to the running turn") ||
				!strings.Contains(payload.Session.Delegation.Responses.Instructions, "turn/steer") ||
				!slices.Contains(payload.Session.Client.DataChannel.Events, "session.thinking.append") {
				t.Fatal("the call must steer active turns and receive new coding messages")
			}
			if callRequests == 1 && (len(tools) != 4 || tools[0].Name != liveTool || tools[1].Name != liveConfirmLanguageTool || tools[2].Name != liveSwitchTool || tools[3].Name != liveListTool) {
				t.Fatal("the default call did not expose the expected coding tools")
			}
			if callRequests == 2 && (len(tools) != 5 || tools[4].Name != "read_coding_session_history") {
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
	if err != nil || !got.KeySaved || got.HistoryEnabled || !got.MatchSessionLanguage || !reflect.DeepEqual(got.Models, models) ||
		got.DelegationModel != delegationModels[0] || !reflect.DeepEqual(got.DelegationModels, delegationModels) {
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
	if _, err := voice.Update(t.Context(), LiveSettingsUpdate{Enabled: true, DelegationModel: "gpt-6-sol"}); err != ErrLiveDelegationModel {
		t.Fatalf("delegation model unavailable to the project was accepted: %v", err)
	}
	wantDelegation = delegationModels[1]
	legacyOptOut := false
	got, err = voice.Update(t.Context(), LiveSettingsUpdate{Enabled: true, HistoryEnabled: &optIn, MatchSessionLanguage: &legacyOptOut, DelegationModel: wantDelegation})
	if err != nil || !got.HistoryEnabled || !got.MatchSessionLanguage || got.DelegationModel != wantDelegation {
		t.Fatalf("voice opt-ins were not saved: %+v, %v", got, err)
	}
	got, err = voice.Update(t.Context(), LiveSettingsUpdate{Enabled: true})
	if err != nil || !got.MatchSessionLanguage || got.DelegationModel != wantDelegation {
		t.Fatalf("an older settings client changed an omitted setting: %+v, %v", got, err)
	}
	reopened, err = NewLiveVoice(dir)
	if err != nil || !reopened.Settings().MatchSessionLanguage || reopened.Settings().DelegationModel != wantDelegation {
		t.Fatal("saved settings did not survive reopening")
	}
	call, err = voice.Start(t.Context(), "v=0\r\n", "hashed-owner")
	if err != nil || !call.HistoryEnabled || callRequests != 2 {
		t.Fatalf("the opted-in call could not read history: %+v, %v", call, err)
	}
}

func TestLiveVoiceLoadsDelegationDefaultsFromOlderSettings(t *testing.T) {
	dir := t.TempDir()
	voice, err := NewLiveVoice(dir)
	if err != nil {
		t.Fatal(err)
	}
	const legacy = `{"enabled":true,"history_enabled":true,"api_key":"sk-twarm-legacy-key-fixture","model":"gpt-live-1","models":["gpt-live-1"]}`
	if err := os.WriteFile(voice.path, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	voice, err = NewLiveVoice(dir)
	if err != nil {
		t.Fatal(err)
	}
	settings := voice.Settings()
	if !settings.Enabled || !settings.HistoryEnabled || settings.Model != "gpt-live-1" || settings.DelegationModel != "gpt-6-luna" {
		t.Fatalf("unexpected migration: %+v", settings)
	}
}

func TestLiveVoiceMatchesCodingLanguage(t *testing.T) {
	voice, err := NewLiveVoice(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key := "sk-twarm-language-fixture"
	voice.config.APIKey = key
	input := LiveLanguageRequest{
		Prompt:  "Check `worker.go` and run `go test`.",
		Samples: []LiveLanguageSample{{Role: "user", Text: "Puoi controllare questo progetto?"}},
	}
	if _, err := voice.MatchCodingLanguage(t.Context(), input, "owner"); err != ErrLiveDisabled {
		t.Fatalf("matching while Live voice is disabled: %v", err)
	}
	voice.config.Enabled = true
	if got, err := voice.MatchCodingLanguage(t.Context(), LiveLanguageRequest{Prompt: input.Prompt}, "owner"); err != ErrLiveLanguageUnclear || got != "" {
		t.Fatalf("empty history returned %q, %v", got, err)
	}
	invalid := LiveLanguageRequest{Prompt: input.Prompt, Samples: []LiveLanguageSample{{Role: "tool", Text: "tool output"}}}
	if _, err := voice.MatchCodingLanguage(t.Context(), invalid, "owner"); err != ErrLiveLanguageInput {
		t.Fatalf("tool samples accepted: %v", err)
	}

	status, outputType := "completed", "output_text"
	var modelText string
	voice.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.String() != "https://api.openai.com/v1/responses" || r.Header.Get("Authorization") != "Bearer "+key {
			t.Fatal("translation did not use the configured OpenAI project")
		}
		var payload struct {
			Model string
			Store *bool
			Input string
			Text  struct{ Format struct{ Strict bool } }
		}
		var request LiveLanguageRequest
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if payload.Model != liveTranslationModel || payload.Store == nil || *payload.Store || !payload.Text.Format.Strict ||
			json.Unmarshal([]byte(payload.Input), &request) != nil || !reflect.DeepEqual(request, input) {
			t.Fatalf("invalid translation request: %+v", payload)
		}
		response, err := json.Marshal(map[string]any{
			"status": status, "output": []any{map[string]any{"type": "message", "content": []any{map[string]string{"type": outputType, "text": modelText}}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(response)))}, nil
	})

	translated := "Controlla `worker.go` ed esegui `go test`."
	modelText = `{"sample_languages":["it"],"source_language":"en","translated_prompt":"` + translated + `"}`
	if got, err := voice.MatchCodingLanguage(t.Context(), input, "owner"); err != nil || got != translated {
		t.Fatalf("translation returned %q, %v", got, err)
	}
	modelText = `{"sample_languages":["en"],"source_language":"en","translated_prompt":""}`
	if got, err := voice.MatchCodingLanguage(t.Context(), input, "owner"); err != nil || got != input.Prompt {
		t.Fatalf("same-language request returned %q, %v", got, err)
	}
	modelText = `{"sample_languages":[""],"source_language":"en","translated_prompt":""}`
	if got, err := voice.MatchCodingLanguage(t.Context(), input, "owner"); err != ErrLiveLanguageUnclear || got != "" {
		t.Fatalf("unclear session language returned %q, %v", got, err)
	}
	input.Samples = append(input.Samples, LiveLanguageSample{Role: "user", Text: "Please look at the project files."})
	modelText = `{"sample_languages":["it","en"],"source_language":"en","translated_prompt":"` + translated + `"}`
	if got, err := voice.MatchCodingLanguage(t.Context(), input, "owner"); err != ErrLiveLanguageUnclear || got != "" {
		t.Fatalf("conflicting samples returned %q, %v", got, err)
	}
	modelText = `{"sample_languages":["it",""],"source_language":"en","translated_prompt":"` + translated + `"}`
	if got, err := voice.MatchCodingLanguage(t.Context(), input, "owner"); err != ErrLiveLanguageUnclear || got != "" {
		t.Fatalf("unclassified user text returned %q, %v", got, err)
	}
	input.Samples = input.Samples[:1]
	for _, tc := range []struct{ status, outputType, text string }{
		{"incomplete", "output_text", modelText},
		{"completed", "refusal", ""},
		{"completed", "output_text", `{}`},
		{"completed", "output_text", `{"sample_languages":["it"],"source_language":"en","translated_prompt":""}`},
		{"completed", "output_text", `{"sample_languages":["unknown"],"source_language":"en","translated_prompt":""}`},
		{"completed", "output_text", `{"sample_languages":[],"source_language":"en","translated_prompt":""}`},
	} {
		status, outputType, modelText = tc.status, tc.outputType, tc.text
		if got, err := voice.MatchCodingLanguage(t.Context(), input, "owner"); err != errLiveLanguageOutput || got != "" {
			t.Fatalf("invalid provider output returned %q, %v", got, err)
		}
	}
	input.Samples = nil
	input.ConfirmedLanguage = "it"
	modelText = `{"sample_languages":[],"source_language":"en","translated_prompt":"` + translated + `"}`
	if got, err := voice.MatchCodingLanguage(t.Context(), input, "owner"); err != nil || got != translated {
		t.Fatalf("confirmed language returned %q, %v", got, err)
	}
	input.ConfirmedLanguage = "und"
	if got, err := voice.MatchCodingLanguage(t.Context(), input, "owner"); err != ErrLiveLanguageInput || got != "" {
		t.Fatalf("invalid confirmed language returned %q, %v", got, err)
	}
}
