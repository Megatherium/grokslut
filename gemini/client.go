// Package gemini reads a user's Gemini history through the private batched RPCs
// used by gemini.google.com. It is read-only and deliberately preserves raw
// positional payloads because Google may change their undocumented shape.
package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	c.mu.Lock()
	for index := range result.Conversations {
		result.Conversations[index].Provider = "gemini"
		result.Conversations[index].ProjectID = "gemini"
		result.Conversations[index].ProjectTitle = "Gemini"
		c.titles[result.Conversations[index].ID] = result.Conversations[index]
	}
	c.mu.Unlock()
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
	c.applyHeaders(req)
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
	c.applyHeaders(req)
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
	body, readErr := readResponseLimited(response, 64<<20, "gemini batch response")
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
	c.applyHeaders(req)
	response, err := c.HTTP.Do(req)
	if err != nil {
		return pageTokens{}, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return pageTokens{}, ErrAuthExpired
	}
	body, err := readResponseLimited(response, 8<<20, "gemini bootstrap response")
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

func (c *Client) applyHeaders(req *http.Request) {
	for name, values := range c.Headers {
		req.Header[name] = append([]string(nil), values...)
	}
}

func readResponseLimited(response *http.Response, limit int64, label string) ([]byte, error) {
	if response.ContentLength > limit {
		return nil, fmt.Errorf("%s exceeds %d MiB limit", label, limit>>20)
	}
	return readLimited(response.Body, limit, label)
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
		for _, raw := range rawArray(json.RawMessage(line)) {
			record := rawArray(raw)
			if len(record) < 3 || rawString(record[1]) != rpc {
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
