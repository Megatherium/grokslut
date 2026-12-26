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
