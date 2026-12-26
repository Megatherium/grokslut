// grokslut-web is a loopback-only UI over the same Go client and session file
// used by the CLI. It never sends a session to a third party.
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/Megatherium/grokslut/auth"
	"github.com/Megatherium/grokslut/exporter"
	"github.com/Megatherium/grokslut/gemini"
	"github.com/Megatherium/grokslut/grok"
	"github.com/Megatherium/grokslut/store"
)

//go:embed page.html
var page string

type app struct {
	mu                sync.RWMutex
	clients           map[string]providerClient
	sessionPaths      map[string]string
	conversationCache map[string][]project
	exportDir         string
	verify            func(context.Context, string, providerClient) error
}
type providerClient interface {
	ListAllConversations(int) ([]grok.ConversationSummary, error)
	LoadConversationProgress(string, grok.LoadProgress) (grok.Thread, error)
	GetMedia(string) (*http.Response, error)
	Verify() error
}
type contextProviderClient interface {
	ListAllConversationsContext(context.Context, int) ([]grok.ConversationSummary, error)
	VerifyContext(context.Context) error
}
type project struct {
	ID            string                     `json:"id"`
	Title         string                     `json:"title"`
	Conversations []grok.ConversationSummary `json:"conversations"`
}
type exportRequest struct {
	Provider string          `json:"provider"`
	IDs      []string        `json:"ids"`
	Format   exporter.Format `json:"format"`
	OutDir   string          `json:"outDir,omitempty"`
}

func main() {
	defaultSession, err := store.DefaultSessionPath()
	if err != nil {
		log.Fatal(err)
	}
	defaultGeminiSession, err := store.DefaultProviderSessionPath("gemini")
	if err != nil {
		log.Fatal(err)
	}
	address := flag.String("listen", "127.0.0.1:8787", "loopback address for the web UI")
	sessionPath := flag.String("session", defaultSession, "shared Grok CLI session file")
	geminiSessionPath := flag.String("gemini-session", defaultGeminiSession, "shared Gemini CLI session file")
	exportDir := flag.String("exports", "exports", "export directory")
	flag.Parse()
	if !isLoopback(*address) {
		log.Fatal("--listen must use localhost or a loopback address")
	}
	a := &app{
		clients:           map[string]providerClient{},
		sessionPaths:      map[string]string{"grok": *sessionPath, "gemini": *geminiSessionPath},
		conversationCache: map[string][]project{},
		exportDir:         *exportDir,
		verify: func(ctx context.Context, _ string, client providerClient) error {
			if contextual, ok := client.(contextProviderClient); ok {
				return contextual.VerifyContext(ctx)
			}
			return client.Verify()
		},
	}
	for _, provider := range []string{"grok", "gemini"} {
		if session, err := store.Load(a.sessionPaths[provider]); err == nil {
			if client, createErr := newProviderClient(provider, session); createErr == nil {
				a.clients[provider] = client
			}
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", a.index)
	mux.HandleFunc("GET /api/status", a.status)
	mux.HandleFunc("POST /api/session", a.saveSession)
	mux.HandleFunc("POST /api/session/{provider}", a.saveProviderSession)
	mux.HandleFunc("POST /api/logout", a.logout)
	mux.HandleFunc("GET /api/conversations", a.conversations)
	mux.HandleFunc("POST /api/export", a.export)
	mux.HandleFunc("POST /api/export-stream", a.exportStream)
	mux.HandleFunc("GET /files/", a.files)
	server := &http.Server{Addr: *address, Handler: secureHeaders(mux)}
	log.Printf("grokslut web UI listening at http://%s", *address)
	log.Fatal(server.ListenAndServe())
}

func (a *app) index(writer http.ResponseWriter, _ *http.Request) {
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(writer, page)
}
func (a *app) status(writer http.ResponseWriter, _ *http.Request) {
	providers := map[string]bool{"grok": a.getClient("grok") != nil, "gemini": a.getClient("gemini") != nil}
	writeJSON(writer, http.StatusOK, map[string]any{"authenticated": providers["grok"] || providers["gemini"], "providers": providers})
}
func (a *app) saveSession(writer http.ResponseWriter, request *http.Request) {
	a.saveSessionFor("grok", writer, request)
}
func (a *app) saveProviderSession(writer http.ResponseWriter, request *http.Request) {
	a.saveSessionFor(request.PathValue("provider"), writer, request)
}
func (a *app) saveSessionFor(provider string, writer http.ResponseWriter, request *http.Request) {
	if !trustedOrigin(request) {
		writeError(writer, http.StatusForbidden, errors.New("untrusted session bridge origin"))
		return
	}
	request.Body = http.MaxBytesReader(writer, request.Body, 1<<20)
	defer func() { _ = request.Body.Close() }()
	raw, err := io.ReadAll(request.Body)
	if err != nil {
		writeError(writer, http.StatusBadRequest, err)
		return
	}
	session, err := auth.FromJSON(raw)
	if err != nil {
		writeError(writer, http.StatusBadRequest, err)
		return
	}
	client, err := newProviderClient(provider, session)
	if err != nil {
		writeError(writer, http.StatusBadRequest, err)
		return
	}
	if a.verify != nil {
		if err := a.verify(request.Context(), provider, client); err != nil {
			writeClientError(writer, err)
			return
		}
	}
	sessionPath := a.sessionPaths[provider]
	if sessionPath == "" {
		writeError(writer, http.StatusBadRequest, errors.New("unsupported provider"))
		return
	}
	if err := store.Save(sessionPath, session); err != nil {
		writeError(writer, http.StatusInternalServerError, err)
		return
	}
	a.mu.Lock()
	if a.clients == nil {
		a.clients = map[string]providerClient{}
	}
	a.clients[provider] = client
	delete(a.conversationCache, provider)
	a.mu.Unlock()
	writeJSON(writer, http.StatusCreated, map[string]bool{"ok": true})
}
func (a *app) logout(writer http.ResponseWriter, request *http.Request) {
	if !trustedOrigin(request) {
		writeError(writer, http.StatusForbidden, errors.New("untrusted request origin"))
		return
	}
	provider := requestedProvider(request)
	sessionPath := a.sessionPaths[provider]
	if sessionPath == "" {
		writeError(writer, http.StatusBadRequest, errors.New("unsupported provider"))
		return
	}
	if err := store.Clear(sessionPath); err != nil {
		writeError(writer, http.StatusInternalServerError, err)
		return
	}
	a.mu.Lock()
	delete(a.clients, provider)
	delete(a.conversationCache, provider)
	a.mu.Unlock()
	writeJSON(writer, http.StatusOK, map[string]bool{"ok": true})
}
func (a *app) conversations(writer http.ResponseWriter, request *http.Request) {
	provider := requestedProvider(request)
	client := a.getClient(provider)
	if client == nil {
		writeError(writer, http.StatusUnauthorized, authExpiredError(provider))
		return
	}
	if request.URL.Query().Get("refresh") != "1" {
		a.mu.RLock()
		cached, found := a.conversationCache[provider]
		a.mu.RUnlock()
		if found {
			writeJSON(writer, http.StatusOK, cached)
			return
		}
	}
	var conversations []grok.ConversationSummary
	var err error
	if contextual, ok := client.(contextProviderClient); ok {
		conversations, err = contextual.ListAllConversationsContext(request.Context(), 100)
	} else {
		conversations, err = client.ListAllConversations(100)
	}
	if err != nil {
		writeClientError(writer, err)
		return
	}
	groups := tree(conversations)
	a.mu.Lock()
	if a.conversationCache == nil {
		a.conversationCache = map[string][]project{}
	}
	a.conversationCache[provider] = groups
	a.mu.Unlock()
	writeJSON(writer, http.StatusOK, groups)
}
func (a *app) export(writer http.ResponseWriter, request *http.Request) {
	if !trustedOrigin(request) {
		writeError(writer, http.StatusForbidden, errors.New("untrusted request origin"))
		return
	}
	var input exportRequest
	if err := json.NewDecoder(http.MaxBytesReader(writer, request.Body, 64<<10)).Decode(&input); err != nil {
		writeError(writer, http.StatusBadRequest, err)
		return
	}
	if len(input.IDs) == 0 {
		writeError(writer, http.StatusBadRequest, errors.New("select at least one conversation"))
		return
	}
	provider := normalizeProvider(input.Provider)
	client := a.getClient(provider)
	if client == nil {
		writeError(writer, http.StatusUnauthorized, authExpiredError(provider))
		return
	}
	targetDir, err := a.resolveExportDir(input.OutDir)
	if err != nil {
		writeError(writer, http.StatusBadRequest, err)
		return
	}
	result, err := (exporter.Exporter{Client: client}).ExportContext(request.Context(), input.IDs, input.Format, targetDir, nil)
	if err != nil {
		writeClientError(writer, err)
		return
	}
	if err := relativizeTo(targetDir, &result); err != nil {
		writeError(writer, http.StatusInternalServerError, err)
		return
	}
	writeJSON(writer, http.StatusOK, result)
}

func (a *app) exportStream(writer http.ResponseWriter, request *http.Request) {
	if !trustedOrigin(request) {
		writeError(writer, http.StatusForbidden, errors.New("untrusted request origin"))
		return
	}
	var input exportRequest
	if err := json.NewDecoder(http.MaxBytesReader(writer, request.Body, 64<<10)).Decode(&input); err != nil {
		writeError(writer, http.StatusBadRequest, err)
		return
	}
	if len(input.IDs) == 0 {
		writeError(writer, http.StatusBadRequest, errors.New("select at least one conversation"))
		return
	}
	provider := normalizeProvider(input.Provider)
	client := a.getClient(provider)
	if client == nil {
		writeError(writer, http.StatusUnauthorized, authExpiredError(provider))
		return
	}

	writer.Header().Set("Content-Type", "application/x-ndjson")
	writer.Header().Set("Cache-Control", "no-store")
	encoder := json.NewEncoder(writer)
	flusher, _ := writer.(http.Flusher)
	send := func(value any) {
		_ = encoder.Encode(value)
		if flusher != nil {
			flusher.Flush()
		}
	}
	result, err := (exporter.Exporter{Client: client}).ExportContext(request.Context(), input.IDs, input.Format, a.exportDir, func(progress exporter.Progress) {
		send(map[string]any{"type": "progress", "progress": progress})
	})
	if err != nil {
		send(map[string]any{"type": "error", "error": err.Error()})
		return
	}
	if err := a.relativize(&result); err != nil {
		send(map[string]any{"type": "error", "error": err.Error()})
		return
	}
	send(map[string]any{"type": "result", "result": result})
}

// resolveExportDir resolves a user-supplied export destination. Because /api/export
// is loopback-only and gated by trustedOrigin, absolute and ~-expanded paths are
// intentionally allowed (except "/") so background queue jobs can write directly to
// user directories like ~/Downloads without browser Save-As prompts.
func (a *app) resolveExportDir(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return a.exportDir, nil
	}
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if trimmed == "~" {
			trimmed = home
		} else {
			trimmed = filepath.Join(home, filepath.FromSlash(strings.TrimPrefix(trimmed, "~/")))
		}
	}
	if filepath.IsAbs(trimmed) {
		cleaned := filepath.Clean(trimmed)
		if cleaned == string(filepath.Separator) {
			return "", errors.New("refusing root directory as download dir")
		}
		return cleaned, nil
	}
	cleaned := filepath.Clean(filepath.FromSlash(trimmed))
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", errors.New("relative download dir cannot escape export root")
	}
	return filepath.Join(a.exportDir, cleaned), nil
}

func (a *app) relativize(result *exporter.Result) error {
	return relativizeTo(a.exportDir, result)
}

func relativizeTo(baseDir string, result *exporter.Result) error {
	for index, item := range result.Paths {
		relative, err := filepath.Rel(baseDir, item)
		if err != nil || strings.HasPrefix(relative, "..") {
			return errors.New("invalid export path")
		}
		result.Paths[index] = filepath.ToSlash(relative)
	}
	return nil
}
func (a *app) files(writer http.ResponseWriter, request *http.Request) {
	relative := filepath.Clean(filepath.FromSlash(strings.TrimPrefix(request.URL.Path, "/files/")))
	if relative == "." || filepath.IsAbs(relative) || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		http.NotFound(writer, request)
		return
	}
	root, err := filepath.EvalSymlinks(a.exportDir)
	if err != nil {
		http.NotFound(writer, request)
		return
	}
	target, err := filepath.EvalSymlinks(filepath.Join(root, relative))
	if err != nil {
		http.NotFound(writer, request)
		return
	}
	withinRoot, err := filepath.Rel(root, target)
	if err != nil || withinRoot == ".." || strings.HasPrefix(withinRoot, ".."+string(filepath.Separator)) {
		http.NotFound(writer, request)
		return
	}
	info, err := os.Stat(target)
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(writer, request)
		return
	}
	http.ServeFile(writer, request, target)
}
func (a *app) getClient(provider string) providerClient {
	provider = normalizeProvider(provider)
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.clients[provider]
}
func normalizeProvider(provider string) string {
	if provider == "" {
		return "grok"
	}
	return provider
}
func requestedProvider(request *http.Request) string {
	return normalizeProvider(request.URL.Query().Get("provider"))
}
func newProviderClient(provider string, session auth.Session) (providerClient, error) {
	switch normalizeProvider(provider) {
	case "grok":
		return grok.NewClient(session, "https://grok.com")
	case "gemini":
		return gemini.NewClient(session, "https://gemini.google.com")
	default:
		return nil, errors.New("unsupported provider")
	}
}
func tree(conversations []grok.ConversationSummary) []project {
	groups := map[string]*project{}
	for _, conversation := range conversations {
		id, title := conversation.ProjectID, conversation.ProjectTitle
		if id == "" {
			id, title = "unfiled", "Unfiled conversations"
		}
		if title == "" {
			title = "Project " + id
		}
		if groups[id] == nil {
			groups[id] = &project{ID: id, Title: title}
		}
		groups[id].Conversations = append(groups[id].Conversations, conversation)
	}
	result := make([]project, 0, len(groups))
	for _, group := range groups {
		sort.Slice(group.Conversations, func(i, j int) bool { return group.Conversations[i].UpdatedAt > group.Conversations[j].UpdatedAt })
		result = append(result, *group)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Title < result[j].Title })
	return result
}
func trustedOrigin(request *http.Request) bool {
	origin := request.Header.Get("Origin")
	if origin == "" || origin == "http://"+request.Host {
		return true
	}
	parsed, err := url.Parse(origin)
	return err == nil && parsed.Scheme == "chrome-extension" && validExtensionID(parsed.Host) && parsed.Path == "" && parsed.RawQuery == "" && parsed.Fragment == ""
}
func validExtensionID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, character := range id {
		if character < 'a' || character > 'p' {
			return false
		}
	}
	return true
}

func isLoopback(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return strings.EqualFold(host, "localhost") || ip != nil && ip.IsLoopback()
}
func authExpiredError(provider string) error {
	if normalizeProvider(provider) == "gemini" {
		return gemini.ErrAuthExpired
	}
	return grok.ErrAuthExpired
}
func writeClientError(writer http.ResponseWriter, err error) {
	if errors.Is(err, grok.ErrAuthExpired) {
		writeError(writer, http.StatusUnauthorized, err)
		return
	}
	writeError(writer, http.StatusBadGateway, err)
}
func writeError(writer http.ResponseWriter, status int, err error) {
	writeJSON(writer, status, map[string]string{"error": err.Error()})
}
func writeJSON(writer http.ResponseWriter, status int, value any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(value)
}
func secureHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("X-Content-Type-Options", "nosniff")
		writer.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'")
		next.ServeHTTP(writer, request)
	})
}
