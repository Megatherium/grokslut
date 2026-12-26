package gemini_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Megatherium/grokslut/auth"
	"github.com/Megatherium/grokslut/gemini"
	"github.com/Megatherium/grokslut/grok"
)

func TestClientListsAndFullyPaginatesHydratedConversation(t *testing.T) {
	loadCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/app":
			_, _ = fmt.Fprint(writer, `<script>window.WIZ_global_data={"SNlM0e":"csrf","cfb2h":"build","FdrFJe":"sid"};</script>`)
		case "/_/BardChatUi/data/batchexecute":
			if !strings.Contains(request.Header.Get("Cookie"), "gemini=test") {
				t.Fatal("Gemini session cookie missing")
			}
			if err := request.ParseForm(); err != nil {
				t.Fatal(err)
			}
			rpc := request.URL.Query().Get("rpcids")
			switch rpc {
			case "MaZiqc":
				batchResponse(writer, rpc, []any{nil, "next", []any{[]any{"c_one", "A Gemini chat", nil, nil, nil, []any{1700000000, 5}}}})
			case "hNvQHb":
				loadCalls++
				if loadCalls == 1 {
					batchResponse(writer, rpc, []any{[]any{turn("c_one", "r_new", "rc_old", "Newest question", "rc_new", "Newest answer", 1700000002)}, "older", nil, []any{}})
					return
				}
				batchResponse(writer, rpc, []any{[]any{turn("c_one", "r_old", "", "Oldest question", "rc_old", "Oldest answer", 1700000001)}, nil, nil, []any{}})
			default:
				http.NotFound(writer, request)
			}
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()

	client := fixtureClient(t, server.URL)
	list, err := client.ListConversations(36, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Conversations) != 1 || list.Conversations[0].Provider != "gemini" || list.Conversations[0].Title != "A Gemini chat" || list.NextCursor != "next" {
		t.Fatalf("unexpected list: %#v", list)
	}
	var progress [][2]int
	thread, err := client.LoadConversationProgress("c_one", func(loaded, total int) {
		progress = append(progress, [2]int{loaded, total})
	})
	if err != nil {
		t.Fatal(err)
	}
	if thread.Conversation.Title != "A Gemini chat" {
		t.Fatalf("got conversation title %q, want %q", thread.Conversation.Title, "A Gemini chat")
	}
	if loadCalls != 2 || len(thread.Responses) != 4 {
		t.Fatalf("loads=%d responses=%d", loadCalls, len(thread.Responses))
	}
	encoded := string(mustJSON(t, thread.Responses))
	for _, expected := range []string{"Newest question", "Newest answer", "Oldest question", "Oldest answer", `"parentResponseId":"rc_old"`} {
		if !strings.Contains(encoded, expected) {
			t.Fatalf("missing hydrated value %q in %s", expected, encoded)
		}
	}
	if got := progress[len(progress)-1]; got != [2]int{4, 4} {
		t.Fatalf("final progress = %v", got)
	}
}

func TestMissingGeminiBootstrapTokensIsAuthFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = fmt.Fprint(writer, "sign in")
	}))
	defer server.Close()
	if err := fixtureClient(t, server.URL).Verify(); err != gemini.ErrAuthExpired {
		t.Fatalf("expected auth error, got %v", err)
	}
}

func TestGeminiAuthExpiredErrorMessageAndUnwrap(t *testing.T) {
	if !errors.Is(gemini.ErrAuthExpired, grok.ErrAuthExpired) {
		t.Fatal("expected gemini.ErrAuthExpired to match grok.ErrAuthExpired via errors.Is")
	}
	msg := strings.ToLower(gemini.ErrAuthExpired.Error())
	if !strings.Contains(msg, "gemini") {
		t.Fatalf("expected gemini in error message, got %q", gemini.ErrAuthExpired.Error())
	}
	if strings.Contains(msg, "grok") {
		t.Fatalf("expected no grok in gemini error message, got %q", gemini.ErrAuthExpired.Error())
	}
}

func TestHTTPAuthFailureTakesPrecedenceOverSizeLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Length", "67108865")
		writer.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	if err := fixtureClient(t, server.URL).Verify(); err != gemini.ErrAuthExpired {
		t.Fatalf("expected auth error, got %v", err)
	}
}

func TestInvalidBatchEnvelopeRefreshesBootstrapTokensAndRetries(t *testing.T) {
	bootstrapCalls := 0
	batchCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/app":
			bootstrapCalls++
			_, _ = fmt.Fprintf(writer, `<script>window.WIZ_global_data={"SNlM0e":"csrf-%d","cfb2h":"build","FdrFJe":"sid"};</script>`, bootstrapCalls)
		case "/_/BardChatUi/data/batchexecute":
			batchCalls++
			if err := request.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if request.Form.Get("at") == "csrf-1" {
				_, _ = fmt.Fprint(writer, ")]}'\n\n17\n[[\"er\",null,401]]\n")
				return
			}
			batchResponse(writer, "MaZiqc", listPayload("", "fresh", "Fresh tokens"))
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()

	result, err := fixtureClient(t, server.URL).ListConversations(1, "")
	if err != nil {
		t.Fatal(err)
	}
	if bootstrapCalls != 2 || batchCalls != 2 {
		t.Fatalf("bootstrap calls = %d, batch calls = %d; want 2 each", bootstrapCalls, batchCalls)
	}
	if len(result.Conversations) != 1 || result.Conversations[0].ID != "fresh" {
		t.Fatalf("unexpected result: %#v", result)
	}
}

func TestListAllConversationsExhaustsPinnedAndRegularCursors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/app" {
			_, _ = fmt.Fprint(writer, `<script>window.WIZ_global_data={"SNlM0e":"csrf","cfb2h":"build","FdrFJe":"sid"};</script>`)
			return
		}
		if err := request.ParseForm(); err != nil {
			t.Fatal(err)
		}
		body := request.Form.Get("f.req")
		switch {
		case strings.Contains(body, `pin-next`):
			batchResponse(writer, "MaZiqc", listPayload("", "p2", "Pinned two"))
		case strings.Contains(body, `[1,null,1]`):
			batchResponse(writer, "MaZiqc", listPayload("pin-next", "p1", "Pinned one"))
		case strings.Contains(body, `regular-next`):
			batchResponse(writer, "MaZiqc", listPayload("", "r2", "Regular two"))
		default:
			batchResponse(writer, "MaZiqc", listPayload("regular-next", "r1", "Regular one"))
		}
	}))
	defer server.Close()

	conversations, err := fixtureClient(t, server.URL).ListAllConversations(100)
	if err != nil {
		t.Fatal(err)
	}
	if len(conversations) != 4 {
		t.Fatalf("got %d conversations: %#v", len(conversations), conversations)
	}
	for _, id := range []string{"p1", "p2", "r1", "r2"} {
		if !containsConversation(conversations, id) {
			t.Fatalf("missing %s from %#v", id, conversations)
		}
	}
}

func TestLoadConversationBackfillsTitleFromListWhenCacheEmpty(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/app":
			_, _ = fmt.Fprint(writer, `<script>window.WIZ_global_data={"SNlM0e":"csrf","cfb2h":"build","FdrFJe":"sid"};</script>`)
		case "/_/BardChatUi/data/batchexecute":
			if err := request.ParseForm(); err != nil {
				t.Fatal(err)
			}
			rpc := request.URL.Query().Get("rpcids")
			switch rpc {
			case "MaZiqc":
				if strings.Contains(request.Form.Get("f.req"), `[1,null,1]`) {
					batchResponse(writer, rpc, []any{nil, nil, []any{}})
					return
				}
				batchResponse(writer, rpc, listPayload("", "c_one", "Backfilled Gemini Title"))
			case "hNvQHb":
				batchResponse(writer, rpc, []any{[]any{turn("c_one", "r1", "", "Hi", "rc1", "Hello", 1700000001)}, nil, nil, []any{}})
			default:
				http.NotFound(writer, request)
			}
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()

	thread, err := fixtureClient(t, server.URL).LoadConversation("c_one")
	if err != nil {
		t.Fatal(err)
	}
	if thread.Conversation.Title != "Backfilled Gemini Title" {
		t.Fatalf("got title %q, want %q", thread.Conversation.Title, "Backfilled Gemini Title")
	}
}

func TestLoadConversationExtractsCanvasesWidgetsAudioPlansAndYouTube(t *testing.T) {
	audioURL := "https://contribution.usercontent.google.com/download?c=abc&filename=overview.mp3"
	canvasTurn := []any{
		[]any{"c_art", "r_canvas"},
		nil,
		[]any{[]any{"Run research"}},
		[]any{[]any{makeCanvasCandidate()}},
		[]any{1700000010, 0},
	}
	widgetTurn := []any{
		[]any{"c_art", "r_widget"},
		nil,
		[]any{[]any{"Visualize it"}},
		[]any{[]any{makeWidgetCandidate()}},
		[]any{1700000011, 0},
	}
	audioPlanTurn := []any{
		[]any{"c_art", "r_audio"},
		nil,
		[]any{[]any{"Make audio and plan"}},
		[]any{[]any{makeAudioAndPlanCandidate(audioURL)}},
		[]any{1700000012, 0},
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/app":
			_, _ = fmt.Fprint(writer, `<script>window.WIZ_global_data={"SNlM0e":"csrf","cfb2h":"build","FdrFJe":"sid"};</script>`)
		case "/_/BardChatUi/data/batchexecute":
			rpc := request.URL.Query().Get("rpcids")
			switch rpc {
			case "MaZiqc":
				batchResponse(writer, rpc, []any{nil, nil, []any{}})
			case "hNvQHb":
				batchResponse(writer, rpc, []any{[]any{canvasTurn, widgetTurn, audioPlanTurn}, nil, nil, []any{}})
			default:
				http.NotFound(writer, request)
			}
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()

	thread, err := fixtureClient(t, server.URL).LoadConversation("c_art")
	if err != nil {
		t.Fatal(err)
	}
	type parsedArtifact struct {
		Ref      string `json:"ref"`
		ID       string `json:"id"`
		Title    string `json:"title"`
		Kind     string `json:"kind"`
		Filename string `json:"filename"`
		MimeType string `json:"mimeType"`
		Content  string `json:"content"`
	}
	type parsedResponse struct {
		ResponseID      string           `json:"responseId"`
		Sender          string           `json:"sender"`
		Message         string           `json:"message"`
		AssetURLs       []string         `json:"assetUrls"`
		FileAttachments []map[string]any `json:"fileAttachments"`
		Artifacts       []parsedArtifact `json:"artifacts"`
	}
	byID := map[string]parsedResponse{}
	for _, raw := range thread.Responses {
		var r parsedResponse
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatal(err)
		}
		byID[r.ResponseID] = r
	}

	// 1. Canvas + citations + YouTube chip
	canvasResp := byID["rc_canvas"]
	if len(canvasResp.Artifacts) != 1 {
		t.Fatalf("expected 1 canvas artifact (excluding YouTube chip), got %d: %#v", len(canvasResp.Artifacts), canvasResp.Artifacts)
	}
	art := canvasResp.Artifacts[0]
	if art.Title != "Lotto ROI Report" || art.Filename != "Lotto ROI Report.md" || art.Kind != "canvas" {
		t.Fatalf("unexpected canvas artifact metadata: %#v", art)
	}
	if !strings.Contains(art.Content, "# Lotto Report") || !strings.Contains(art.Content, "## Sources") || !strings.Contains(art.Content, "https://example.org/source") {
		t.Fatalf("canvas content missing body or sources: %s", art.Content)
	}
	if strings.Contains(canvasResp.Message, "immersive_entry_chip") || !strings.Contains(canvasResp.Message, "[Lotto ROI Report]("+art.Ref+")") {
		t.Fatalf("canvas placeholder not rewritten: %q", canvasResp.Message)
	}
	if strings.Contains(canvasResp.Message, "youtube_content") || !strings.Contains(canvasResp.Message, "[Toad TUI Demo](https://www.youtube.com/watch?v=NQngyU3Vamc)") {
		t.Fatalf("YouTube placeholder not rewritten: %q", canvasResp.Message)
	}

	// 2. Interactive HTML widgets (cand[41])
	widgetResp := byID["rc_widget"]
	if len(widgetResp.Artifacts) != 2 {
		t.Fatalf("expected 2 widget artifacts, got %d", len(widgetResp.Artifacts))
	}
	w1, w2 := widgetResp.Artifacts[0], widgetResp.Artifacts[1]
	if w1.Title != "Air Defense Calculator" || w1.Filename != "Air Defense Calculator.html" || w1.MimeType != "text/html" {
		t.Fatalf("unexpected widget 1 metadata: %#v", w1)
	}
	if strings.HasPrefix(strings.TrimSpace(w1.Content), "```") || !strings.HasPrefix(w1.Content, "<!DOCTYPE html>") {
		t.Fatalf("widget 1 HTML fence not unwrapped: %q", w1.Content)
	}
	if w2.Title != "Power Balance" || w2.Filename != "Power Balance.html" {
		t.Fatalf("generic title did not fall back to h2: %#v", w2)
	}
	if !strings.Contains(widgetResp.Message, w1.Ref) || !strings.Contains(widgetResp.Message, w2.Ref) {
		t.Fatalf("widget links not appended to message: %q", widgetResp.Message)
	}

	// 3. Audio Overview action card + Deep Research plan
	audioResp := byID["rc_audio"]
	if len(audioResp.AssetURLs) != 1 || audioResp.AssetURLs[0] != audioURL {
		t.Fatalf("unexpected audio assetUrls: %#v", audioResp.AssetURLs)
	}
	if len(audioResp.FileAttachments) != 1 || audioResp.FileAttachments[0]["name"] != "overview.mp3" || audioResp.FileAttachments[0]["mimeType"] != "audio/mpeg" {
		t.Fatalf("unexpected audio fileAttachments: %#v", audioResp.FileAttachments)
	}
	if strings.Contains(audioResp.Message, "action_card_content") || !strings.Contains(audioResp.Message, "[Audio Overview: Episode Title]("+audioURL+")") {
		t.Fatalf("audio placeholder not rewritten: %q", audioResp.Message)
	}
	if strings.Contains(audioResp.Message, "deep_research_confirmation_content") || !strings.Contains(audioResp.Message, "### Research Plan: Lotto Plan") || !strings.Contains(audioResp.Message, "**1. Research Websites**") {
		t.Fatalf("research plan placeholder not rewritten: %q", audioResp.Message)
	}
}

func makeCanvasCandidate() []any {
	cand := make([]any, 31)
	cand[0] = "rc_canvas"
	cand[1] = []any{"Done.\n\nhttp://googleusercontent.com/immersive_entry_chip/0\n\nhttp://googleusercontent.com/youtube_content/4"}
	cand[12] = []any{nil, nil, nil, nil, nil, nil, nil, nil, map[string]any{
		"57": []any{[]any{[]any{"http://googleusercontent.com/immersive_entry_chip/0"}, "c_art_uuid-1", "uuid-1", "Lotto ROI Report", "rev-1", []any{1700000000, 0}, nil, 3}},
	}}
	cand[30] = []any{
		[]any{
			"c_art_uuid-1", "rev-1", "Lotto ROI Report", "uuid-1", "# Lotto Report\n\nBody [1].",
			[]any{map[string]any{"44": []any{[]any{[]any{"[1]"}, []any{[]any{nil, nil, nil, []any{[]any{"https://t0.gstatic.com/faviconV2?url=https://example.org", "https://example.org/source", "Example Source"}, 1}}}}}}},
			nil, nil, nil, "uuid-1", 3,
		},
		[]any{
			"c_art_video_0_NQngyU3Vamc", "rev-v", "Toad TUI Demo", nil, "http://googleusercontent.com/youtube_content/4",
			[]any{nil, nil, nil, nil, []any{[]any{[]any{"http://googleusercontent.com/youtube_content/4"}, nil, nil, nil, []any{[]any{[]any{"Toad TUI Demo", "NQngyU3Vamc", "https://www.youtube.com/watch?v=NQngyU3Vamc", "Channel"}}}}}},
			nil, nil, nil, nil, 13,
		},
	}
	return cand
}

func makeWidgetCandidate() []any {
	cand := make([]any, 42)
	cand[0] = "rc_widget"
	cand[1] = []any{"Here are your widgets."}
	cand[41] = []any{
		[]any{"im_1", nil, nil, nil, "```html\n<!DOCTYPE html>\n<html><head><title>Air Defense Calculator</title></head><body>ok</body></html>\n```", nil, nil, nil, nil, nil, 2},
		[]any{"im_2", nil, nil, nil, "```html\n<!DOCTYPE html>\n<html><head><title>Generated widgets</title></head><body><h2><span>Power</span> Balance</h2></body></html>\n```", nil, nil, nil, nil, nil, 2},
	}
	return cand
}

func makeAudioAndPlanCandidate(audioURL string) []any {
	cand := make([]any, 13)
	cand[0] = "rc_audio"
	cand[1] = []any{"Audio:\nhttp://googleusercontent.com/action_card_content/2\n\nPlan:\nhttp://googleusercontent.com/deep_research_confirmation_content/0"}
	cand[12] = []any{nil, nil, nil, nil, nil, nil, nil, nil, map[string]any{
		"35": []any{[]any{
			[]any{"http://googleusercontent.com/action_card_content/2", nil, nil, nil, nil, nil, []any{"", "", nil, "audio_gen"}},
			map[string]any{"124": []any{
				nil,
				[]any{nil, 4, "overview.mp3", nil, nil, nil, nil, []any{"https://lh3.googleusercontent.com/gg/skip=m140", audioURL}, 2, nil, nil, "audio/mpeg"},
				"Gemini Audio Overview",
				nil,
				"Episode Title",
			}},
		}},
		"56": []any{
			"Lotto Plan",
			[]any{[]any{1, "Research Websites", "Gather official prize plans."}},
			nil,
			nil,
			[]any{"http://googleusercontent.com/deep_research_confirmation_content/0"},
		},
	}}
	return cand
}

func listPayload(cursor, id, title string) []any {
	var cursorValue any
	if cursor != "" {
		cursorValue = cursor
	}
	return []any{nil, cursorValue, []any{[]any{id, title, nil, nil, nil, []any{1700000000, 0}}}}
}

func containsConversation(conversations []grok.ConversationSummary, id string) bool {
	for _, conversation := range conversations {
		if conversation.ID == id {
			return true
		}
	}
	return false
}

func turn(conversationID, humanID, parentID, humanText, assistantID, assistantText string, seconds int64) []any {
	var parent any
	if parentID != "" {
		parent = []any{conversationID, "older-request", parentID}
	}
	return []any{
		[]any{conversationID, humanID},
		parent,
		[]any{[]any{humanText}},
		[]any{[]any{[]any{assistantID, []any{assistantText}}}},
		[]any{seconds, 0},
	}
}

func batchResponse(writer http.ResponseWriter, rpc string, payload any) {
	inner, _ := json.Marshal(payload)
	outer, _ := json.Marshal([]any{[]any{"wrb.fr", rpc, string(inner), nil, nil, nil, "generic"}})
	_, _ = fmt.Fprintf(writer, ")]}'\n\n%d\n%s\n", len(outer), outer)
}

func fixtureClient(t *testing.T, rawURL string) *gemini.Client {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	client, err := gemini.NewClient(auth.Session{Cookies: []auth.Cookie{{Name: "gemini", Value: "test", Domain: parsed.Hostname()}}}, rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}
