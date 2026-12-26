// Package gemini reads a user's Gemini history through the private batched RPCs
// used by gemini.google.com. It is read-only and deliberately preserves raw
// positional payloads because Google may change their undocumented shape.
package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Megatherium/grokslut/auth"
	"github.com/Megatherium/grokslut/grok"
)

const (
	listRPC              = "MaZiqc"
	loadRPC              = "hNvQHb"
	conversationPageSize = 100
)

type authExpiredError struct{}

func (authExpiredError) Error() string {
	return "gemini session expired or was rejected; sign in again and refresh the session"
}

func (authExpiredError) Unwrap() error {
	return grok.ErrAuthExpired
}

var ErrAuthExpired error = authExpiredError{}
var errInvalidBatchPayload = errors.New("invalid Gemini batch payload")

type Client struct {
	BaseURL *url.URL
	HTTP    *http.Client
	Headers http.Header

	mu     sync.Mutex
	tokens pageTokens
	titles map[string]grok.ConversationSummary
	reqid  atomic.Uint64
}

type pageTokens struct {
	At, Build, SID string
}

func NewClient(session auth.Session, baseURL string) (*Client, error) {
	if baseURL == "" {
		baseURL = "https://gemini.google.com"
	}
	base, err := url.Parse(strings.TrimSuffix(baseURL, "/"))
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" {
		return nil, fmt.Errorf("base URL must be HTTP(S) with a host")
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	httpClient := &http.Client{Jar: jar, Timeout: 90 * time.Second}
	if err := session.Apply(httpClient, base.String()); err != nil {
		return nil, err
	}
	headers := make(http.Header)
	for name, value := range session.Headers {
		if strings.EqualFold(name, "user-agent") || strings.EqualFold(name, "accept-language") {
			headers.Set(name, value)
		}
	}
	client := &Client{BaseURL: base, HTTP: httpClient, Headers: headers, titles: map[string]grok.ConversationSummary{}}
	client.reqid.Store(uint64(time.Now().UnixNano() % 900000))
	return client, nil
}

func (c *Client) Verify() error {
	return c.VerifyContext(context.Background())
}

func (c *Client) VerifyContext(ctx context.Context) error {
	_, err := c.ListConversationsContext(ctx, 1, "")
	return err
}

func (c *Client) ListConversations(pageSize int, cursor string) (grok.ListResult, error) {
	return c.ListConversationsContext(context.Background(), pageSize, cursor)
}

func (c *Client) ListConversationsContext(ctx context.Context, pageSize int, cursor string) (grok.ListResult, error) {
	return c.listConversations(ctx, pageSize, cursor, false)
}

func (c *Client) listConversations(ctx context.Context, pageSize int, cursor string, pinned bool) (grok.ListResult, error) {
	if pageSize < 1 {
		pageSize = 36
	}
	if pageSize > 100 {
		pageSize = 100
	}
	var cursorValue any
	if cursor != "" {
		cursorValue = cursor
	}
	flag := 0
	if pinned {
		flag = 1
	}
	raw, err := c.call(ctx, listRPC, []any{pageSize, cursorValue, []any{flag, nil, 1}}, "/")
	if err != nil {
		return grok.ListResult{}, err
	}
	result, err := decodeConversationList(raw)
	if err != nil {
		return grok.ListResult{}, err
	}
	for index := range result.Conversations {
		result.Conversations[index].Provider = "gemini"
		result.Conversations[index].ProjectID = "gemini"
		result.Conversations[index].ProjectTitle = "Gemini"
		c.mu.Lock()
		c.titles[result.Conversations[index].ID] = result.Conversations[index]
		c.mu.Unlock()
	}
	return result, nil
}

func (c *Client) ListAllConversations(pageSize int) ([]grok.ConversationSummary, error) {
	return c.ListAllConversationsContext(context.Background(), pageSize)
}

func (c *Client) ListAllConversationsContext(ctx context.Context, pageSize int) ([]grok.ConversationSummary, error) {
	seen := map[string]bool{}
	var all []grok.ConversationSummary
	appendUnique := func(values []grok.ConversationSummary) {
		for _, value := range values {
			if value.ID != "" && !seen[value.ID] {
				seen[value.ID] = true
				all = append(all, value)
			}
		}
	}
	walk := func(pinned bool) error {
		cursor := ""
		seenCursors := map[string]bool{}
		for page := 0; page < 1000; page++ {
			result, err := c.listConversations(ctx, pageSize, cursor, pinned)
			if err != nil {
				return err
			}
			appendUnique(result.Conversations)
			if result.NextCursor == "" {
				return nil
			}
			if result.NextCursor == cursor || seenCursors[result.NextCursor] {
				return errors.New("gemini returned a repeated conversation-list cursor")
			}
			seenCursors[result.NextCursor] = true
			cursor = result.NextCursor
		}
		return errors.New("gemini conversation-list pagination exceeded 1000 pages")
	}
	if err := walk(true); err != nil {
		return nil, err
	}
	if err := walk(false); err != nil {
		return nil, err
	}
	return all, nil
}

func (c *Client) LoadConversation(id string) (grok.Thread, error) {
	return c.LoadConversationContext(context.Background(), id)
}

func (c *Client) LoadConversationContext(ctx context.Context, id string) (grok.Thread, error) {
	return c.LoadConversationProgressContext(ctx, id, nil)
}

func (c *Client) LoadConversationProgress(id string, progress grok.LoadProgress) (grok.Thread, error) {
	return c.LoadConversationProgressContext(context.Background(), id, progress)
}

func (c *Client) LoadConversationProgressContext(ctx context.Context, id string, progress grok.LoadProgress) (grok.Thread, error) {
	if id == "" {
		return grok.Thread{}, errors.New("conversation id is required")
	}
	c.mu.Lock()
	conversation, found := c.titles[id]
	emptyCache := len(c.titles) == 0
	c.mu.Unlock()
	if (!found || conversation.Title == "" || conversation.Title == "Untitled Gemini conversation") && emptyCache {
		_, _ = c.ListAllConversationsContext(ctx, 100)
		c.mu.Lock()
		conversation, found = c.titles[id]
		c.mu.Unlock()
	}
	if !found {
		conversation = grok.ConversationSummary{Provider: "gemini", ID: id, Title: "Gemini conversation " + id, ProjectID: "gemini", ProjectTitle: "Gemini"}
	} else if conversation.Title == "" {
		conversation.Title = "Gemini conversation " + id
	}
	thread := grok.Thread{Conversation: conversation}
	var pages []json.RawMessage
	cursor := ""
	seenCursors := map[string]bool{}
	loaded := 0
	if progress != nil {
		progress(0, conversationPageSize*2)
	}
	for page := 0; page < 10000; page++ {
		var cursorValue any
		if cursor != "" {
			cursorValue = cursor
		}
		raw, err := c.call(ctx, loadRPC, []any{id, conversationPageSize, cursorValue, 1, []any{1}, []any{4}, nil, 1}, "/app/"+url.PathEscape(id))
		if err != nil {
			return grok.Thread{}, err
		}
		pages = append(pages, raw)
		responses, nextCursor, err := decodeConversationPage(raw, id, page)
		if err != nil {
			return grok.Thread{}, err
		}
		thread.Responses = append(thread.Responses, responses...)
		loaded += len(responses)
		total := loaded
		if nextCursor != "" {
			total += conversationPageSize * 2
		}
		if progress != nil {
			progress(loaded, total)
		}
		if nextCursor == "" {
			thread.Nodes, err = json.Marshal(pages)
			if err != nil {
				return grok.Thread{}, err
			}
			return thread, nil
		}
		if nextCursor == cursor || seenCursors[nextCursor] {
			return grok.Thread{}, errors.New("gemini returned a repeated conversation cursor")
		}
		seenCursors[nextCursor] = true
		cursor = nextCursor
	}
	return grok.Thread{}, errors.New("gemini conversation pagination exceeded 10000 pages")
}

func (c *Client) GetMedia(assetURL string) (*http.Response, error) {
	return c.GetMediaContext(context.Background(), assetURL)
}

func (c *Client) GetMediaContext(ctx context.Context, assetURL string) (*http.Response, error) {
	asset, err := url.Parse(assetURL)
	if err != nil || (asset.Scheme != "http" && asset.Scheme != "https") || asset.Hostname() == "" {
		return nil, errors.New("invalid media URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.String(), nil)
	if err != nil {
		return nil, err
	}
	for name, values := range c.Headers {
		req.Header[name] = append([]string(nil), values...)
	}
	response, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		_ = response.Body.Close()
		return nil, ErrAuthExpired
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		_ = response.Body.Close()
		return nil, &grok.HTTPError{Status: response.StatusCode}
	}
	return response, nil
}

func (c *Client) call(ctx context.Context, rpc string, args any, sourcePath string) (json.RawMessage, error) {
	for attempt := 0; attempt < 2; attempt++ {
		tokens, err := c.pageTokens(ctx)
		if err != nil {
			return nil, err
		}
		payload, err := c.callWithTokens(ctx, rpc, args, sourcePath, tokens)
		if attempt == 0 && errors.Is(err, errInvalidBatchPayload) {
			c.invalidatePageTokens(tokens)
			continue
		}
		return payload, err
	}
	return nil, errInvalidBatchPayload
}

func (c *Client) callWithTokens(ctx context.Context, rpc string, args any, sourcePath string, tokens pageTokens) (json.RawMessage, error) {
	inner, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	envelope, err := json.Marshal([]any{[]any{[]any{rpc, string(inner), nil, "generic"}}})
	if err != nil {
		return nil, err
	}
	query := url.Values{
		"rpcids":      {rpc},
		"source-path": {sourcePath},
		"bl":          {tokens.Build},
		"f.sid":       {tokens.SID},
		"hl":          {"en"},
		"_reqid":      {strconv.FormatUint(c.reqid.Add(1), 10)},
		"rt":          {"c"},
	}
	endpoint := *c.BaseURL
	endpoint.Path = "/_/BardChatUi/data/batchexecute"
	endpoint.RawQuery = query.Encode()
	form := url.Values{"f.req": {string(envelope)}, "at": {tokens.At}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	for name, values := range c.Headers {
		req.Header[name] = append([]string(nil), values...)
	}
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")
	req.Header.Set("Origin", c.BaseURL.Scheme+"://"+c.BaseURL.Host)
	req.Header.Set("Referer", c.BaseURL.ResolveReference(&url.URL{Path: sourcePath}).String())
	response, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return nil, ErrAuthExpired
	}
	if response.ContentLength > 64<<20 {
		return nil, fmt.Errorf("gemini batch response exceeds 64 MiB limit")
	}
	body, readErr := readLimited(response.Body, 64<<20, "gemini batch response")
	if readErr != nil {
		return nil, readErr
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, &grok.HTTPError{Status: response.StatusCode, Body: string(body[:min(len(body), 500)])}
	}
	payload, err := decodeBatchResponse(body, rpc)
	if err != nil {
		return nil, err
	}
	return payload, nil
}

func (c *Client) invalidatePageTokens(used pageTokens) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tokens == used {
		c.tokens = pageTokens{}
	}
}

func (c *Client) pageTokens(ctx context.Context) (pageTokens, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tokens.At != "" && c.tokens.Build != "" && c.tokens.SID != "" {
		return c.tokens, nil
	}
	endpoint := c.BaseURL.ResolveReference(&url.URL{Path: "/app"})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return pageTokens{}, err
	}
	for name, values := range c.Headers {
		req.Header[name] = append([]string(nil), values...)
	}
	response, err := c.HTTP.Do(req)
	if err != nil {
		return pageTokens{}, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return pageTokens{}, ErrAuthExpired
	}
	if response.ContentLength > 8<<20 {
		return pageTokens{}, fmt.Errorf("gemini bootstrap response exceeds 8 MiB limit")
	}
	body, err := readLimited(response.Body, 8<<20, "gemini bootstrap response")
	if err != nil {
		return pageTokens{}, err
	}
	tokens := pageTokens{At: pageValue(body, "SNlM0e"), Build: pageValue(body, "cfb2h"), SID: pageValue(body, "FdrFJe")}
	if tokens.At == "" || tokens.Build == "" || tokens.SID == "" {
		return pageTokens{}, ErrAuthExpired
	}
	c.tokens = tokens
	return tokens, nil
}

func readLimited(reader io.Reader, limit int64, label string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s exceeds %d MiB limit", label, limit>>20)
	}
	return data, nil
}

func pageValue(body []byte, key string) string {
	pattern := regexp.MustCompile(`"` + regexp.QuoteMeta(key) + `":"((?:\\.|[^"\\])*)"`)
	match := pattern.FindSubmatch(body)
	if len(match) != 2 {
		return ""
	}
	value, err := strconv.Unquote(`"` + string(match[1]) + `"`)
	if err != nil {
		return ""
	}
	return value
}

func decodeBatchResponse(body []byte, rpc string) (json.RawMessage, error) {
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "[[") {
			continue
		}
		var outer []json.RawMessage
		if json.Unmarshal([]byte(line), &outer) != nil {
			continue
		}
		for _, raw := range outer {
			var record []json.RawMessage
			if json.Unmarshal(raw, &record) != nil || len(record) < 3 || rawString(record[1]) != rpc {
				continue
			}
			var encoded string
			if json.Unmarshal(record[2], &encoded) != nil {
				continue
			}
			if json.Valid([]byte(encoded)) {
				return json.RawMessage(encoded), nil
			}
		}
	}
	return nil, fmt.Errorf("%w: Gemini %s response did not contain a valid payload", errInvalidBatchPayload, rpc)
}

func decodeConversationList(raw json.RawMessage) (grok.ListResult, error) {
	var payload []json.RawMessage
	if err := json.Unmarshal(raw, &payload); err != nil || len(payload) < 3 {
		return grok.ListResult{}, errors.New("invalid Gemini conversation list payload")
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(payload[2], &entries); err != nil {
		return grok.ListResult{}, errors.New("invalid Gemini conversation entries")
	}
	result := grok.ListResult{NextCursor: rawString(payload[1]), Raw: raw}
	for _, entry := range entries {
		var fields []json.RawMessage
		if json.Unmarshal(entry, &fields) != nil {
			continue
		}
		id, title := stringIndex(fields, 0), stringIndex(fields, 1)
		if id == "" {
			continue
		}
		result.Conversations = append(result.Conversations, grok.ConversationSummary{
			Provider:  "gemini",
			ID:        id,
			Title:     fallback(title, "Untitled Gemini conversation"),
			UpdatedAt: timestampIndex(fields, 5),
			Raw:       entry,
		})
	}
	return result, nil
}

func decodeConversationPage(raw json.RawMessage, conversationID string, page int) ([]json.RawMessage, string, error) {
	var payload []json.RawMessage
	if err := json.Unmarshal(raw, &payload); err != nil || len(payload) < 2 {
		return nil, "", errors.New("invalid Gemini conversation payload")
	}
	var turns []json.RawMessage
	if err := json.Unmarshal(payload[0], &turns); err != nil {
		return nil, "", errors.New("invalid Gemini turn list")
	}
	var responses []json.RawMessage
	for index, rawTurn := range turns {
		var turn []json.RawMessage
		if json.Unmarshal(rawTurn, &turn) != nil {
			continue
		}
		humanID := nestedString(turn, 0, 1)
		if humanID == "" {
			humanID = fmt.Sprintf("%s-human-%d-%d", conversationID, page, index)
		}
		parentID := nestedString(turn, 1, 2)
		createdAt := timestampIndex(turn, 4)
		humanText := nestedString(turn, 2, 0, 0)
		attachments, assetURLs := turnAttachments(turn)
		for _, attachment := range attachments {
			humanText += "\n\n[Attachment: " + attachment.Name + "](" + attachment.URL + ")"
		}
		human := map[string]any{
			"provider":         "gemini",
			"responseId":       humanID,
			"parentResponseId": parentID,
			"sender":           "human",
			"message":          humanText,
			"createTime":       createdAt,
			"geminiTurn":       rawTurn,
		}
		if len(attachments) > 0 {
			human["fileAttachments"] = attachments
			human["assetUrls"] = assetURLs
		}
		if encoded, err := json.Marshal(human); err == nil {
			responses = append(responses, encoded)
		}
		assistantID := nestedString(turn, 3, 0, 0, 0)
		assistantText := nestedStrings(turn, 3, 0, 0, 1)
		effectiveAssistantID := assistantID
		if effectiveAssistantID == "" {
			effectiveAssistantID = fmt.Sprintf("%s-assistant-%d-%d", conversationID, page, index)
		}
		var assistantAttachments []attachment
		var assistantAssetURLs []string
		var artifacts []inlineArtifact
		if candRaw := nestedRaw(turn, 3, 0, 0); len(candRaw) > 0 {
			var cand []json.RawMessage
			if json.Unmarshal(candRaw, &cand) == nil {
				extraMap := parseCandidateExtensions(cand)
				if planRaw, ok := extraMap["56"]; ok {
					if placeholder, md := parseResearchPlan(planRaw); md != "" {
						assistantText = replacePlaceholderOrAppend(assistantText, placeholder, md)
					}
				}
				if cardsRaw, ok := extraMap["35"]; ok {
					cardAttachments, cardURLs, cardLinks := parseActionCardMedia(cardsRaw)
					assistantAttachments = append(assistantAttachments, cardAttachments...)
					assistantAssetURLs = append(assistantAssetURLs, cardURLs...)
					for _, link := range cardLinks {
						assistantText = replacePlaceholderOrAppend(assistantText, link.placeholder, link.markdown)
					}
				}
				placeholderByID, titleByID := parseCanvasChips(extraMap["57"])
				if len(cand) > 30 && len(cand[30]) > 0 {
					var canvasArts []inlineArtifact
					var links []placeholderLink
					canvasArts, links = parseCanvasItems(cand[30], effectiveAssistantID, len(artifacts), placeholderByID, titleByID)
					artifacts = append(artifacts, canvasArts...)
					for _, link := range links {
						assistantText = replacePlaceholderOrAppend(assistantText, link.placeholder, link.markdown)
					}
				}
				if len(cand) > 41 && len(cand[41]) > 0 {
					widgetArts, links := parseWidgetItems(cand[41], effectiveAssistantID, len(artifacts))
					artifacts = append(artifacts, widgetArts...)
					for _, link := range links {
						assistantText = replacePlaceholderOrAppend(assistantText, link.placeholder, link.markdown)
					}
				}
			}
		}
		if assistantID == "" && assistantText == "" && len(artifacts) == 0 && len(assistantAssetURLs) == 0 {
			continue
		}
		assistantID = effectiveAssistantID
		assistant := map[string]any{
			"provider":         "gemini",
			"responseId":       assistantID,
			"parentResponseId": humanID,
			"sender":           "assistant",
			"message":          assistantText,
			"createTime":       createdAt,
		}
		if len(assistantAttachments) > 0 {
			assistant["fileAttachments"] = assistantAttachments
			assistant["assetUrls"] = assistantAssetURLs
		}
		if len(artifacts) > 0 {
			assistant["artifacts"] = artifacts
		}
		if encoded, err := json.Marshal(assistant); err == nil {
			responses = append(responses, encoded)
		}
	}
	return responses, rawString(payload[1]), nil
}

type attachment struct {
	Name     string `json:"name"`
	MimeType string `json:"mimeType,omitempty"`
	URL      string `json:"url"`
}

type inlineArtifact struct {
	Ref      string `json:"ref"`
	ID       string `json:"id,omitempty"`
	Title    string `json:"title"`
	Kind     string `json:"kind,omitempty"`
	Filename string `json:"filename,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Content  string `json:"content"`
}

type placeholderLink struct {
	placeholder string
	markdown    string
}

var (
	outerFencePattern = regexp.MustCompile("(?s)^```([A-Za-z0-9_+.-]*)[ \\t]*\\r?\\n(.*)\\r?\\n```$")
	htmlTitlePattern  = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	htmlH1Pattern     = regexp.MustCompile(`(?is)<h1[^>]*>(.*?)</h1>`)
	htmlH2Pattern     = regexp.MustCompile(`(?is)<h2[^>]*>(.*?)</h2>`)
	htmlTagPattern    = regexp.MustCompile(`<[^>]+>`)
)

func parseCandidateExtensions(cand []json.RawMessage) map[string]json.RawMessage {
	raw := nestedRaw(cand, 12, 8)
	if len(raw) == 0 {
		return nil
	}
	var out map[string]json.RawMessage
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
}

func replacePlaceholderOrAppend(text, placeholder, replacement string) string {
	if placeholder != "" && strings.Contains(text, placeholder) {
		return strings.ReplaceAll(text, placeholder, replacement)
	}
	if strings.TrimSpace(text) == "" {
		return replacement
	}
	return strings.TrimRight(text, "\n") + "\n\n" + replacement
}

func parseResearchPlan(raw json.RawMessage) (string, string) {
	var plan []json.RawMessage
	if json.Unmarshal(raw, &plan) != nil || len(plan) < 2 {
		return "", ""
	}
	title := stringIndex(plan, 0)
	var steps []json.RawMessage
	if json.Unmarshal(plan[1], &steps) != nil || len(steps) == 0 {
		return "", ""
	}
	var builder strings.Builder
	builder.WriteString("### Research Plan")
	if title != "" {
		builder.WriteString(": ")
		builder.WriteString(title)
	}
	wroteStep := false
	for idx, rawStep := range steps {
		var step []json.RawMessage
		if json.Unmarshal(rawStep, &step) != nil {
			continue
		}
		stepNum := intIndex(step, 0)
		if stepNum <= 0 {
			stepNum = idx + 1
		}
		label := strings.TrimSpace(stringIndex(step, 1))
		body := strings.TrimSpace(stringIndex(step, 2))
		if label == "" && body == "" {
			continue
		}
		builder.WriteString("\n\n")
		if label != "" {
			fmt.Fprintf(&builder, "**%d. %s**", stepNum, label)
			if body != "" {
				builder.WriteString("\n")
			}
		}
		if body != "" {
			builder.WriteString(body)
		}
		wroteStep = true
	}
	if !wroteStep {
		return "", ""
	}
	placeholder := nestedString(plan, 4, 0)
	if placeholder == "" {
		placeholder = "http://googleusercontent.com/deep_research_confirmation_content/0"
	}
	return placeholder, builder.String()
}

func parseActionCardMedia(raw json.RawMessage) ([]attachment, []string, []placeholderLink) {
	var cards []json.RawMessage
	if json.Unmarshal(raw, &cards) != nil {
		return nil, nil, nil
	}
	var attachments []attachment
	var urls []string
	var links []placeholderLink
	for _, rawEntry := range cards {
		var entry []json.RawMessage
		if json.Unmarshal(rawEntry, &entry) != nil || len(entry) < 2 {
			continue
		}
		placeholder := nestedString(entry, 0, 0)
		var cardMap map[string]json.RawMessage
		if json.Unmarshal(entry[1], &cardMap) != nil || len(cardMap) == 0 {
			continue
		}
		// Prefer key "124" (audio_gen), otherwise inspect any map entry whose [1] holds a file record.
		orderedKeys := make([]string, 0, len(cardMap))
		if _, ok := cardMap["124"]; ok {
			orderedKeys = append(orderedKeys, "124")
		}
		for key := range cardMap {
			if key != "124" {
				orderedKeys = append(orderedKeys, key)
			}
		}
		for _, key := range orderedKeys {
			var card []json.RawMessage
			if json.Unmarshal(cardMap[key], &card) != nil || len(card) < 2 {
				continue
			}
			var fileRecord []json.RawMessage
			if json.Unmarshal(card[1], &fileRecord) != nil || len(fileRecord) <= 7 {
				continue
			}
			assetURL := pickAssetURL(fileRecord)
			if assetURL == "" {
				continue
			}
			name := stringIndex(fileRecord, 2)
			if name == "" {
				name = "Gemini media"
			}
			mimeType := stringIndex(fileRecord, 11)
			title := fallback(stringIndex(card, 4), fallback(stringIndex(card, 2), name))
			attachments = append(attachments, attachment{Name: name, MimeType: mimeType, URL: assetURL})
			urls = append(urls, assetURL)
			label := title
			if strings.HasPrefix(strings.ToLower(mimeType), "audio/") || key == "124" {
				label = "Audio Overview: " + title
			}
			links = append(links, placeholderLink{
				placeholder: placeholder,
				markdown:    "[" + label + "](" + assetURL + ")",
			})
			break
		}
	}
	return attachments, urls, links
}

func parseCanvasChips(raw json.RawMessage) (map[string]string, map[string]string) {
	placeholderByID := map[string]string{}
	titleByID := map[string]string{}
	if len(raw) == 0 {
		return placeholderByID, titleByID
	}
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return placeholderByID, titleByID
	}
	for _, rawEntry := range entries {
		var entry []json.RawMessage
		if json.Unmarshal(rawEntry, &entry) != nil {
			continue
		}
		placeholder := nestedString(entry, 0, 0)
		fullID := stringIndex(entry, 1)
		canvasUUID := stringIndex(entry, 2)
		title := stringIndex(entry, 3)
		for _, id := range []string{fullID, canvasUUID} {
			if id == "" {
				continue
			}
			if placeholder != "" {
				placeholderByID[id] = placeholder
			}
			if title != "" {
				titleByID[id] = title
			}
		}
	}
	return placeholderByID, titleByID
}

func parseCanvasItems(raw json.RawMessage, assistantID string, startCount int, placeholderByID, titleByID map[string]string) ([]inlineArtifact, []placeholderLink) {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil, nil
	}
	var artifacts []inlineArtifact
	var links []placeholderLink
	for _, rawItem := range items {
		var item []json.RawMessage
		if json.Unmarshal(rawItem, &item) != nil {
			continue
		}
		kind := intIndex(item, 10)
		if kind == 13 {
			// YouTube tool chip — rewrite dead placeholder to watch URL, never emit as a canvas file.
			placeholder := nestedString(item, 5, 4, 0, 0, 0)
			if placeholder == "" {
				placeholder = stringIndex(item, 4)
			}
			watchURL := nestedString(item, 5, 4, 0, 4, 0, 0, 2)
			title := fallback(nestedString(item, 5, 4, 0, 4, 0, 0, 0), fallback(stringIndex(item, 2), "YouTube video"))
			if placeholder != "" && strings.HasPrefix(watchURL, "http") {
				links = append(links, placeholderLink{
					placeholder: placeholder,
					markdown:    "[" + title + "](" + watchURL + ")",
				})
			}
			continue
		}
		rawBody := stringIndex(item, 4)
		trimmed := strings.TrimSpace(rawBody)
		if trimmed == "" || isPlaceholderURL(trimmed) {
			continue
		}
		id := stringIndex(item, 0)
		canvasUUID := fallback(stringIndex(item, 3), stringIndex(item, 9))
		title := fallback(stringIndex(item, 2), fallback(titleByID[id], fallback(titleByID[canvasUUID], "Gemini Canvas")))
		content, ext, mimeType := unwrapArtifactContent(rawBody, kind)
		if ext == ".md" {
			content = appendSources(content, parseCanvasCitations(item))
		}
		seq := startCount + len(artifacts) + 1
		ref := fmt.Sprintf("artifact://%s/%d", assistantID, seq)
		artifacts = append(artifacts, inlineArtifact{
			Ref:      ref,
			ID:       id,
			Title:    title,
			Kind:     artifactKindLabel(kind, ext),
			Filename: title + ext,
			MimeType: mimeType,
			Content:  content,
		})
		placeholder := placeholderByID[id]
		if placeholder == "" {
			placeholder = placeholderByID[canvasUUID]
		}
		linkText := title
		if placeholder == "" {
			linkText = "Canvas: " + title
		}
		links = append(links, placeholderLink{
			placeholder: placeholder,
			markdown:    "[" + linkText + "](" + ref + ")",
		})
	}
	return artifacts, links
}

func parseWidgetItems(raw json.RawMessage, assistantID string, startCount int) ([]inlineArtifact, []placeholderLink) {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil, nil
	}
	var artifacts []inlineArtifact
	var links []placeholderLink
	for _, rawItem := range items {
		var item []json.RawMessage
		if json.Unmarshal(rawItem, &item) != nil {
			continue
		}
		rawBody := stringIndex(item, 4)
		if strings.TrimSpace(rawBody) == "" {
			continue
		}
		id := stringIndex(item, 0)
		kind := intIndex(item, 10)
		if kind == 0 {
			kind = 2
		}
		content, ext, mimeType := unwrapArtifactContent(rawBody, kind)
		title := htmlWidgetTitle(stringIndex(item, 2), id, content)
		seq := startCount + len(artifacts) + 1
		ref := fmt.Sprintf("artifact://%s/%d", assistantID, seq)
		artifactKind := "html"
		if ext != ".html" {
			artifactKind = artifactKindLabel(kind, ext)
		}
		artifacts = append(artifacts, inlineArtifact{
			Ref:      ref,
			ID:       id,
			Title:    title,
			Kind:     artifactKind,
			Filename: title + ext,
			MimeType: mimeType,
			Content:  content,
		})
		links = append(links, placeholderLink{
			markdown: "[Interactive visualization: " + title + "](" + ref + ")",
		})
	}
	return artifacts, links
}

type citation struct {
	Marker string
	Title  string
	URL    string
}

func parseCanvasCitations(item []json.RawMessage) []citation {
	if len(item) <= 5 || len(item[5]) == 0 {
		return nil
	}
	var metaList []map[string]json.RawMessage
	if json.Unmarshal(item[5], &metaList) != nil {
		return nil
	}
	var out []citation
	seen := map[string]bool{}
	for _, meta := range metaList {
		rawCits, ok := meta["44"]
		if !ok {
			continue
		}
		var entries []json.RawMessage
		if json.Unmarshal(rawCits, &entries) != nil {
			continue
		}
		for _, rawEntry := range entries {
			var entry []json.RawMessage
			if json.Unmarshal(rawEntry, &entry) != nil || len(entry) < 2 {
				continue
			}
			marker := nestedString(entry, 0, 0)
			var groups []json.RawMessage
			if json.Unmarshal(entry[1], &groups) != nil {
				continue
			}
			for _, rawGroup := range groups {
				var group []json.RawMessage
				if json.Unmarshal(rawGroup, &group) != nil {
					continue
				}
				var source []json.RawMessage
				if nested := nestedRaw(group, 3, 0); len(nested) > 0 {
					_ = json.Unmarshal(nested, &source)
				}
				sourceURL := stringIndex(source, 1)
				if !strings.HasPrefix(sourceURL, "http") || seen[sourceURL] {
					continue
				}
				seen[sourceURL] = true
				title := fallback(strings.TrimSpace(stringIndex(source, 2)), sourceURL)
				out = append(out, citation{Marker: marker, Title: title, URL: sourceURL})
			}
		}
	}
	return out
}

func appendSources(content string, citations []citation) string {
	if len(citations) == 0 {
		return content
	}
	if strings.Contains(content, "\n## Sources") || strings.HasPrefix(strings.TrimSpace(content), "## Sources") {
		return content
	}
	var builder strings.Builder
	builder.WriteString(strings.TrimRight(content, "\n"))
	builder.WriteString("\n\n## Sources\n")
	for _, cit := range citations {
		builder.WriteString("\n- ")
		if cit.Marker != "" {
			builder.WriteString(cit.Marker)
			builder.WriteString(" ")
		}
		builder.WriteString("[")
		builder.WriteString(cit.Title)
		builder.WriteString("](")
		builder.WriteString(cit.URL)
		builder.WriteString(")")
	}
	builder.WriteString("\n")
	return builder.String()
}

func unwrapArtifactContent(rawBody string, kind int) (content, ext, mimeType string) {
	trimmed := strings.TrimSpace(rawBody)
	lang := ""
	inner := trimmed
	if match := outerFencePattern.FindStringSubmatch(trimmed); len(match) == 3 {
		lang = strings.ToLower(strings.TrimSpace(match[1]))
		candidate := match[2]
		lowerCandidate := strings.ToLower(strings.TrimSpace(candidate))
		if lang == "html" || lang == "htm" || strings.HasPrefix(lowerCandidate, "<!doctype html") || strings.HasPrefix(lowerCandidate, "<html") {
			inner = candidate
		} else if lang != "" || kind == 2 {
			if !hasBareFenceLine(candidate) {
				inner = candidate
			}
		}
	}
	switch lang {
	case "html", "htm":
		return inner, ".html", "text/html"
	case "svg":
		return inner, ".svg", "image/svg+xml"
	case "xml":
		return inner, ".xml", "application/xml"
	case "json":
		return inner, ".json", "application/json"
	case "css":
		return inner, ".css", "text/css"
	case "js", "javascript":
		return inner, ".js", "text/javascript"
	case "ts", "typescript":
		return inner, ".ts", "text/typescript"
	case "tsx":
		return inner, ".tsx", "text/plain"
	case "jsx":
		return inner, ".jsx", "text/plain"
	case "py", "python":
		return inner, ".py", "text/x-python"
	case "go", "golang":
		return inner, ".go", "text/plain"
	case "sh", "bash", "zsh", "shell":
		return inner, ".sh", "text/x-shellscript"
	case "yaml", "yml":
		return inner, ".yaml", "application/yaml"
	case "sql":
		return inner, ".sql", "text/plain"
	case "csv":
		return inner, ".csv", "text/csv"
	case "md", "markdown":
		return inner, ".md", "text/markdown"
	}
	lower := strings.ToLower(strings.TrimSpace(inner))
	if strings.HasPrefix(lower, "<!doctype html") || strings.HasPrefix(lower, "<html") {
		return inner, ".html", "text/html"
	}
	if strings.HasPrefix(lower, "<svg") {
		return inner, ".svg", "image/svg+xml"
	}
	return rawBody, ".md", "text/markdown"
}

func hasBareFenceLine(s string) bool {
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) == "```" {
			return true
		}
	}
	return false
}

func artifactKindLabel(kind int, ext string) string {
	switch {
	case kind == 3:
		return "canvas"
	case ext == ".html":
		return "html"
	case ext == ".svg":
		return "svg"
	case ext != ".md":
		return "code"
	default:
		return "canvas"
	}
}

func htmlWidgetTitle(explicit, id, content string) string {
	if t := strings.TrimSpace(explicit); t != "" {
		return t
	}
	if m := htmlTitlePattern.FindStringSubmatch(content); len(m) == 2 {
		cleaned := cleanHTMLText(m[1])
		lower := strings.ToLower(cleaned)
		if cleaned != "" && lower != "generated widgets" && lower != "document" {
			return cleaned
		}
	}
	for _, pat := range []*regexp.Regexp{htmlH1Pattern, htmlH2Pattern} {
		if m := pat.FindStringSubmatch(content); len(m) == 2 {
			if cleaned := cleanHTMLText(m[1]); cleaned != "" {
				return cleaned
			}
		}
	}
	return fallback(strings.TrimSpace(id), "Interactive visualization")
}

func cleanHTMLText(raw string) string {
	stripped := htmlTagPattern.ReplaceAllString(raw, " ")
	unescaped := html.UnescapeString(stripped)
	return strings.Join(strings.Fields(unescaped), " ")
}

func isPlaceholderURL(value string) bool {
	return strings.HasPrefix(value, "http://googleusercontent.com/") || strings.HasPrefix(value, "https://googleusercontent.com/")
}

func pickAssetURL(record []json.RawMessage) string {
	var candidates []string
	if len(record) > 7 {
		_ = json.Unmarshal(record[7], &candidates)
	}
	assetURL := ""
	if len(candidates) > 1 {
		assetURL = candidates[1]
	} else if len(candidates) == 1 {
		assetURL = candidates[0]
	}
	if !strings.HasPrefix(assetURL, "http") {
		return ""
	}
	return assetURL
}

func intIndex(values []json.RawMessage, index int) int {
	if index < 0 || index >= len(values) {
		return 0
	}
	var value int
	_ = json.Unmarshal(values[index], &value)
	return value
}

func turnAttachments(turn []json.RawMessage) ([]attachment, []string) {
	raw := nestedRaw(turn, 2, 0, 4, 0, 4)
	var records []json.RawMessage
	if json.Unmarshal(raw, &records) != nil {
		return nil, nil
	}
	var attachments []attachment
	var urls []string
	for _, rawRecord := range records {
		var record []json.RawMessage
		if json.Unmarshal(rawRecord, &record) != nil {
			continue
		}
		var candidates []string
		if len(record) > 7 {
			_ = json.Unmarshal(record[7], &candidates)
		}
		assetURL := ""
		if len(candidates) > 1 {
			assetURL = candidates[1]
		} else if len(candidates) == 1 {
			assetURL = candidates[0]
		}
		if !strings.HasPrefix(assetURL, "http") {
			continue
		}
		name := stringIndex(record, 2)
		if name == "" {
			name = "Gemini attachment"
		}
		attachments = append(attachments, attachment{Name: name, MimeType: stringIndex(record, 11), URL: assetURL})
		urls = append(urls, assetURL)
	}
	return attachments, urls
}

func nestedString(values []json.RawMessage, indexes ...int) string {
	current := nestedRaw(values, indexes...)
	return rawString(current)
}

func nestedRaw(values []json.RawMessage, indexes ...int) json.RawMessage {
	current, _ := json.Marshal(values)
	for _, index := range indexes {
		var array []json.RawMessage
		if json.Unmarshal(current, &array) != nil || index < 0 || index >= len(array) {
			return nil
		}
		current = array[index]
	}
	return current
}

func nestedStrings(values []json.RawMessage, indexes ...int) string {
	var current json.RawMessage
	current, _ = json.Marshal(values)
	for _, index := range indexes {
		var array []json.RawMessage
		if json.Unmarshal(current, &array) != nil || index < 0 || index >= len(array) {
			return ""
		}
		current = array[index]
	}
	var stringsValue []string
	if json.Unmarshal(current, &stringsValue) == nil {
		return strings.Join(stringsValue, "\n")
	}
	return rawString(current)
}

func stringIndex(values []json.RawMessage, index int) string {
	if index < 0 || index >= len(values) {
		return ""
	}
	return rawString(values[index])
}

func timestampIndex(values []json.RawMessage, index int) string {
	if index < 0 || index >= len(values) {
		return ""
	}
	var timestamp []int64
	if json.Unmarshal(values[index], &timestamp) != nil || len(timestamp) == 0 {
		return ""
	}
	nanoseconds := int64(0)
	if len(timestamp) > 1 {
		nanoseconds = timestamp[1]
	}
	return time.Unix(timestamp[0], nanoseconds).UTC().Format(time.RFC3339Nano)
}

func rawString(raw json.RawMessage) string {
	var value string
	_ = json.Unmarshal(raw, &value)
	return value
}

func fallback(value, defaultValue string) string {
	if value == "" {
		return defaultValue
	}
	return value
}
