// Package exporter writes provider threads as Markdown, normalized JSON, raw JSON, or ZIP.
package exporter

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Megatherium/grokslut/grok"
)

type Format string

const (
	Markdown Format = "markdown"
	JSON     Format = "json"
	RawJSON  Format = "raw-json"
	ZIP      Format = "zip"
)

type Result struct {
	Paths    []string `json:"paths"`
	Warnings []string `json:"warnings"`
}
type Progress struct {
	Phase   string `json:"phase"`
	Current int    `json:"current"`
	Total   int    `json:"total"`
	ID      string `json:"id"`
}
type ProgressFunc func(Progress)

type HistoryClient interface {
	LoadConversationProgress(string, grok.LoadProgress) (grok.Thread, error)
	GetMedia(string) (*http.Response, error)
}

type contextHistoryClient interface {
	LoadConversationProgressContext(context.Context, string, grok.LoadProgress) (grok.Thread, error)
	GetMediaContext(context.Context, string) (*http.Response, error)
}

type Exporter struct{ Client HistoryClient }

func (e Exporter) Export(ids []string, format Format, outDir string, progress ProgressFunc) (Result, error) {
	return e.ExportContext(context.Background(), ids, format, outDir, progress)
}

func (e Exporter) ExportContext(ctx context.Context, ids []string, format Format, outDir string, progress ProgressFunc) (Result, error) {
	if len(ids) == 0 {
		return Result{}, fmt.Errorf("select at least one conversation")
	}
	if format != Markdown && format != JSON && format != RawJSON && format != ZIP {
		return Result{}, fmt.Errorf("format must be markdown, json, raw-json, or zip")
	}
	if err := os.MkdirAll(outDir, 0700); err != nil {
		return Result{}, err
	}
	threads := make([]grok.Thread, 0, len(ids))
	for index, id := range ids {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		notify(progress, Progress{Phase: "loading", Current: index + 1, Total: len(ids), ID: id})
		thread, err := e.loadConversation(ctx, id, func(loaded, total int) {
			notify(progress, Progress{Phase: "responses", Current: loaded, Total: total, ID: id})
		})
		if err != nil {
			return Result{}, err
		}
		threads = append(threads, thread)
	}
	if format == ZIP {
		return e.writeZIP(ctx, threads, outDir, progress)
	}
	result := Result{}
	for index, thread := range threads {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		directory, err := uniqueDir(outDir, SafeName(thread.Conversation.Title))
		if err != nil {
			return Result{}, err
		}
		files, warnings, err := e.writeDirectory(ctx, thread, directory, format)
		if err != nil {
			return Result{}, err
		}
		result.Paths = append(result.Paths, files...)
		result.Warnings = append(result.Warnings, warnings...)
		notify(progress, Progress{Phase: "writing", Current: index + 1, Total: len(threads), ID: thread.Conversation.ID})
	}
	return result, nil
}

func (e Exporter) loadConversation(ctx context.Context, id string, progress grok.LoadProgress) (grok.Thread, error) {
	if client, ok := e.Client.(contextHistoryClient); ok {
		return client.LoadConversationProgressContext(ctx, id, progress)
	}
	return e.Client.LoadConversationProgress(id, progress)
}

func (e Exporter) getMedia(ctx context.Context, assetURL string) (*http.Response, error) {
	if client, ok := e.Client.(contextHistoryClient); ok {
		return client.GetMediaContext(ctx, assetURL)
	}
	return e.Client.GetMedia(assetURL)
}

func (e Exporter) writeZIP(ctx context.Context, threads []grok.Thread, outDir string, progress ProgressFunc) (Result, error) {
	base := "grokslut-export-" + time.Now().UTC().Format("20060102T150405Z")
	if len(threads) == 1 {
		base = SafeName(threads[0].Conversation.Title)
	}
	file, name, err := createUniqueFile(outDir, base, ".zip")
	if err != nil {
		return Result{}, err
	}
	zipWriter := zip.NewWriter(file)
	result := Result{Paths: []string{name}}
	complete := false
	defer func() {
		if !complete {
			_ = zipWriter.Close()
			_ = file.Close()
			_ = os.Remove(name)
		}
	}()
	usedPrefixes := map[string]bool{}
	for index, thread := range threads {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		title := SafeName(thread.Conversation.Title)
		prefixName := uniqueName(title, usedPrefixes)
		prefix := prefixName + "/"
		media, warnings := e.downloadMedia(ctx, thread.Responses)
		result.Warnings = append(result.Warnings, warnings...)
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		if err := zipText(zipWriter, prefix+title+".md", RenderMarkdown(thread, media.replacements)); err != nil {
			return Result{}, err
		}
		if err := zipJSON(zipWriter, prefix+title+".json", thread, false, media.replacements); err != nil {
			return Result{}, err
		}
		for _, item := range media.items {
			if err := zipBytes(zipWriter, prefix+"media/"+item.Name, item.Data); err != nil {
				return Result{}, err
			}
		}
		notify(progress, Progress{Phase: "writing", Current: index + 1, Total: len(threads), ID: thread.Conversation.ID})
	}
	if err := zipWriter.Close(); err != nil {
		return Result{}, err
	}
	if err := file.Close(); err != nil {
		return Result{}, err
	}
	complete = true
	return result, nil
}

func (e Exporter) writeDirectory(ctx context.Context, thread grok.Thread, directory string, format Format) ([]string, []string, error) {
	media, warnings := e.downloadMedia(ctx, thread.Responses)
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	var paths []string
	base := SafeName(thread.Conversation.Title)
	if format == Markdown {
		target := filepath.Join(directory, base+".md")
		if err := os.WriteFile(target, []byte(RenderMarkdown(thread, media.replacements)), 0600); err != nil {
			return nil, nil, err
		}
		paths = append(paths, target)
	}
	if format == JSON || format == RawJSON {
		suffix := ".json"
		if format == RawJSON {
			suffix = ".raw.json"
		}
		target := filepath.Join(directory, base+suffix)
		if err := writeThreadJSON(target, thread, format == RawJSON, media.replacements); err != nil {
			return nil, nil, err
		}
		paths = append(paths, target)
	}
	for _, item := range media.items {
		target := filepath.Join(directory, "media", item.Name)
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return nil, nil, err
		}
		if err := os.WriteFile(target, item.Data, 0600); err != nil {
			return nil, nil, err
		}
		paths = append(paths, target)
	}
	return paths, warnings, nil
}

type downloadedMedia struct {
	items        []mediaItem
	replacements map[string]string
}
type mediaItem struct {
	Name string
	Data []byte
}

func (e Exporter) downloadMedia(ctx context.Context, responses []json.RawMessage) (downloadedMedia, []string) {
	result := downloadedMedia{replacements: map[string]string{}}
	var warnings []string
	seen := map[string]bool{}
	for _, raw := range responses {
		if ctx.Err() != nil {
			break
		}
		for _, assetURL := range MediaURLs(raw) {
			if ctx.Err() != nil {
				return result, warnings
			}
			if seen[assetURL] {
				continue
			}
			seen[assetURL] = true
			response, err := e.getMedia(ctx, assetURL)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("could not download media %s: %v", redactURL(assetURL), err))
				continue
			}
			if response.ContentLength > 64<<20 {
				_ = response.Body.Close()
				warnings = append(warnings, fmt.Sprintf("could not download media %s: media exceeds 64 MiB limit", redactURL(assetURL)))
				continue
			}
			data, readErr := readLimited(response.Body, 64<<20, "media")
			_ = response.Body.Close()
			if readErr != nil {
				warnings = append(warnings, fmt.Sprintf("could not download media %s: %v", redactURL(assetURL), readErr))
				continue
			}
			filename := mediaFilename(len(result.items)+1, response.Header.Get("Content-Disposition"), response.Header.Get("Content-Type"), assetURL)
			result.items = append(result.items, mediaItem{filename, data})
			result.replacements[assetURL] = "media/" + filename
		}
	}
	for _, raw := range responses {
		if ctx.Err() != nil {
			break
		}
		for _, art := range inlineArtifacts(raw) {
			if ctx.Err() != nil {
				return result, warnings
			}
			if art.Content == "" {
				continue
			}
			if len(art.Content) > 64<<20 {
				warnings = append(warnings, fmt.Sprintf("could not write artifact %q: artifact exceeds 64 MiB limit", defaultString(art.Title, art.ID)))
				continue
			}
			filename := artifactFilename(len(result.items)+1, art)
			result.items = append(result.items, mediaItem{filename, []byte(art.Content)})
			if art.Ref != "" {
				result.replacements[art.Ref] = "media/" + filename
			}
		}
	}
	return result, warnings
}

type responseArtifact struct {
	Ref      string `json:"ref"`
	ID       string `json:"id"`
	Title    string `json:"title"`
	Kind     string `json:"kind"`
	Filename string `json:"filename"`
	MimeType string `json:"mimeType"`
	Content  string `json:"content"`
}

func inlineArtifacts(raw json.RawMessage) []responseArtifact {
	var wrapper struct {
		Artifacts []responseArtifact `json:"artifacts"`
	}
	if json.Unmarshal(raw, &wrapper) != nil {
		return nil
	}
	return wrapper.Artifacts
}

func mediaFilename(index int, contentDisposition, contentType, assetURL string) string {
	rawName := ""
	if contentDisposition != "" {
		if _, params, err := mime.ParseMediaType(contentDisposition); err == nil {
			rawName = params["filename"]
		}
	}
	if rawName == "" {
		if parsed, err := url.Parse(assetURL); err == nil {
			rawName = parsed.Query().Get("filename")
		}
	}
	if rawName == "" {
		if parsed, err := url.Parse(assetURL); err == nil {
			rawName = filepath.Base(parsed.Path)
		}
	}
	rawName = filepath.Base(strings.ReplaceAll(rawName, "\\", "/"))
	ext := filepath.Ext(rawName)
	if !fileExtension.MatchString(ext) {
		ext = ""
	}
	stem := strings.TrimSuffix(rawName, ext)
	if stem == "" || stem == "." || stem == "/" {
		stem = "asset"
	}
	if ext == "" {
		ext = extension(contentType, assetURL)
	}
	return fmt.Sprintf("%03d-%s%s", index, SafeName(stem), ext)
}

func artifactFilename(index int, art responseArtifact) string {
	rawName := strings.TrimSpace(art.Filename)
	rawName = filepath.Base(strings.ReplaceAll(rawName, "\\", "/"))
	ext := filepath.Ext(rawName)
	if !fileExtension.MatchString(ext) {
		ext = ""
	}
	stem := ""
	if rawName != "" && rawName != "." && rawName != "/" {
		stem = strings.TrimSuffix(rawName, ext)
	}
	if stem == "" {
		stem = defaultString(art.Title, defaultString(art.ID, "artifact"))
	}
	if ext == "" {
		ext = extension(art.MimeType, art.Filename)
	}
	if ext == "" {
		ext = ".md"
	}
	return fmt.Sprintf("%03d-%s%s", index, SafeName(stem), ext)
}

func RenderMarkdown(thread grok.Thread, replacements map[string]string) string {
	conversation := thread.Conversation
	lines := []string{"---", "id: " + quote(conversation.ID), "title: " + quote(conversation.Title), "created_at: " + quote(conversation.CreatedAt), "updated_at: " + quote(conversation.UpdatedAt), "---", "", "# " + conversation.Title, ""}
	responses := append([]json.RawMessage(nil), thread.Responses...)
	sortResponses(responses)
	replacementKeys := make([]string, 0, len(replacements))
	for remote := range replacements {
		replacementKeys = append(replacementKeys, remote)
	}
	sort.Slice(replacementKeys, func(i, j int) bool {
		return len(replacementKeys[i]) > len(replacementKeys[j])
	})
	for _, raw := range responses {
		author, id, parent, body := responseFields(raw)
		for _, remote := range replacementKeys {
			body = strings.ReplaceAll(body, remote, replacements[remote])
		}
		body = strings.TrimSpace(body)
		if body == "" {
			continue
		}
		heading := "## " + author
		if id != "" {
			heading += " (" + id + ")"
		}
		lines = append(lines, heading, "", body, "")
		if parent != "" {
			lines = append(lines, "_Parent response: "+parent+"_", "")
		}
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n") + "\n"
}

func MediaURLs(raw json.RawMessage) []string {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return nil
	}
	var result []string
	var collect func(any, bool)
	collect = func(current any, eligible bool) {
		switch item := current.(type) {
		case string:
			if eligible && strings.HasPrefix(item, "http") {
				result = append(result, item)
			}
		case []any:
			for _, entry := range item {
				collect(entry, eligible)
			}
		case map[string]any:
			for key, entry := range item {
				collect(entry, eligible || mediaKey.MatchString(key))
			}
		}
	}
	collect(value, false)
	return result
}

var (
	mediaKey      = regexp.MustCompile(`(?i)^(generatedImageUrls|imageUrls|assetUrls|attachments?|media)$`)
	fileExtension = regexp.MustCompile(`^\.[A-Za-z0-9]{1,5}$`)
)

func responseFields(raw json.RawMessage) (author, id, parent, body string) {
	var object map[string]any
	_ = json.Unmarshal(raw, &object)
	author = stringAt(object, "author", "role", "sender")
	if nested, ok := object["author"].(map[string]any); ok {
		author = stringAt(nested, "role", "name")
	}
	author = authorLabel(defaultString(author, "unknown"))
	id = stringAt(object, "id", "responseId")
	parent = stringAt(object, "parentResponseId", "parentId", "parent_id")
	body = contentAt(object)
	return
}
func contentAt(object map[string]any) string {
	for _, key := range []string{"message", "content", "text"} {
		if result := contentString(object[key]); result != "" {
			return result
		}
	}
	for _, key := range []string{"response"} {
		if nested, ok := object[key].(map[string]any); ok {
			if result := contentAt(nested); result != "" {
				return result
			}
		}
	}
	return ""
}
func contentString(value any) string {
	switch item := value.(type) {
	case string:
		return item
	case map[string]any:
		return defaultString(contentString(item["text"]), contentString(item["content"]))
	case []any:
		var values []string
		for _, entry := range item {
			values = append(values, contentString(entry))
		}
		return strings.Join(values, "\n")
	}
	return ""
}
func stringAt(object map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := object[key].(string); ok && value != "" {
			return value
		}
	}
	return ""
}
func responseTime(raw json.RawMessage) string {
	var object map[string]any
	_ = json.Unmarshal(raw, &object)
	return stringAt(object, "createTime", "createdAt", "created_at", "timestamp")
}
func authorLabel(author string) string {
	switch strings.ToLower(author) {
	case "assistant":
		return "Assistant"
	case "human":
		return "Human"
	case "user":
		return "User"
	case "system":
		return "System"
	case "unknown":
		return "Unknown"
	default:
		return author
	}
}

func sortResponses(responses []json.RawMessage) {
	sort.SliceStable(responses, func(i, j int) bool {
		leftRaw, rightRaw := responseTime(responses[i]), responseTime(responses[j])
		left, leftOK := parseResponseTime(leftRaw)
		right, rightOK := parseResponseTime(rightRaw)
		if leftOK && rightOK {
			return left.Before(right)
		}
		if leftOK != rightOK {
			return leftOK
		}
		return leftRaw < rightRaw
	})
}

func parseResponseTime(value string) (time.Time, bool) {
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return parsed, true
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		return time.Unix(seconds, 0).UTC(), true
	}
	return time.Time{}, false
}
func defaultString(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
func quote(value string) string { encoded, _ := json.Marshal(value); return string(encoded) }

func writeThreadJSON(target string, thread grok.Thread, raw bool, replacements map[string]string) error {
	var buffer bytes.Buffer
	if err := encodeThread(&buffer, thread, raw, replacements); err != nil {
		return err
	}
	return os.WriteFile(target, buffer.Bytes(), 0600)
}
func zipText(writer *zip.Writer, name, value string) error {
	return zipBytes(writer, name, []byte(value))
}
func zipJSON(writer *zip.Writer, name string, thread grok.Thread, raw bool, replacements map[string]string) error {
	var buffer bytes.Buffer
	if err := encodeThread(&buffer, thread, raw, replacements); err != nil {
		return err
	}
	return zipBytes(writer, name, buffer.Bytes())
}
func zipBytes(writer *zip.Writer, name string, data []byte) error {
	destination, err := writer.Create(name)
	if err != nil {
		return err
	}
	_, err = destination.Write(data)
	return err
}
func encodeThread(writer io.Writer, thread grok.Thread, raw bool, replacements map[string]string) error {
	if !raw {
		return encodeNormalizedThread(writer, thread, replacements)
	}
	conversation := thread.Conversation.Raw
	if len(conversation) == 0 {
		var err error
		conversation, err = json.Marshal(thread.Conversation)
		if err != nil {
			return err
		}
	}
	_, err := writer.Write([]byte(`{"conversation":`))
	if err != nil {
		return err
	}
	if _, err = writer.Write(conversation); err != nil {
		return err
	}
	if _, err = writer.Write([]byte(`,"responses":`)); err != nil {
		return err
	}
	responses, err := json.Marshal(thread.Responses)
	if err != nil {
		return err
	}
	if _, err = writer.Write(responses); err != nil {
		return err
	}
	_, err = writer.Write([]byte("}\n"))
	return err
}

type normalizedThread struct {
	Conversation grok.ConversationSummary `json:"conversation"`
	Responses    []normalizedResponse     `json:"responses"`
}

type normalizedArtifact struct {
	ID       string `json:"id,omitempty"`
	Title    string `json:"title"`
	Kind     string `json:"kind,omitempty"`
	Filename string `json:"filename,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Path     string `json:"path,omitempty"`
}

type normalizedResponse struct {
	Provider         string               `json:"provider"`
	ResponseID       string               `json:"responseId"`
	ParentResponseID string               `json:"parentResponseId,omitempty"`
	Sender           string               `json:"sender"`
	Message          string               `json:"message"`
	CreateTime       string               `json:"createTime,omitempty"`
	AssetURLs        []string             `json:"assetUrls,omitempty"`
	Artifacts        []normalizedArtifact `json:"artifacts,omitempty"`
}

func encodeNormalizedThread(writer io.Writer, thread grok.Thread, replacements map[string]string) error {
	provider := thread.Conversation.Provider
	if provider == "" {
		provider = "grok"
	}
	conversation := thread.Conversation
	conversation.Provider = provider
	responses := append([]json.RawMessage(nil), thread.Responses...)
	sortResponses(responses)
	normalized := normalizedThread{Conversation: conversation, Responses: make([]normalizedResponse, 0, len(responses))}
	for _, raw := range responses {
		author, id, parent, message := responseFields(raw)
		responseProvider := provider
		var object map[string]any
		if json.Unmarshal(raw, &object) == nil {
			responseProvider = defaultString(stringAt(object, "provider"), provider)
		}
		var normArtifacts []normalizedArtifact
		for _, art := range inlineArtifacts(raw) {
			normArtifacts = append(normArtifacts, normalizedArtifact{
				ID:       art.ID,
				Title:    art.Title,
				Kind:     art.Kind,
				Filename: art.Filename,
				MimeType: art.MimeType,
				Path:     replacements[art.Ref],
			})
		}
		normalized.Responses = append(normalized.Responses, normalizedResponse{
			Provider:         responseProvider,
			ResponseID:       id,
			ParentResponseID: parent,
			Sender:           strings.ToLower(author),
			Message:          message,
			CreateTime:       responseTime(raw),
			AssetURLs:        uniqueStrings(MediaURLs(raw)),
			Artifacts:        normArtifacts,
		})
	}
	encoder := json.NewEncoder(writer)
	encoder.SetIndent("", "  ")
	return encoder.Encode(normalized)
}

func uniqueStrings(values []string) []string {
	seen := map[string]bool{}
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value != "" && !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}
func SafeName(value string) string {
	value = strings.ReplaceAll(value, "/", " ")
	value = strings.ReplaceAll(value, "..", " ")
	var builder strings.Builder
	for _, char := range strings.TrimSpace(value) {
		if unicode.IsLetter(char) || unicode.IsDigit(char) || strings.ContainsRune("._-", char) {
			builder.WriteRune(char)
		} else {
			builder.WriteRune('_')
		}
	}
	result := strings.Trim(strings.TrimSpace(builder.String()), ". ")
	if len(result) > 80 {
		result = result[:80]
		for !utf8.ValidString(result) {
			result = result[:len(result)-1]
		}
	}
	return defaultString(result, "conversation")
}
func uniqueDir(parent, name string) (string, error) {
	for index := 1; ; index++ {
		suffix := ""
		if index > 1 {
			suffix = fmt.Sprintf("-%d", index)
		}
		target := filepath.Join(parent, name+suffix)
		if err := os.Mkdir(target, 0700); err == nil {
			return target, nil
		} else if !os.IsExist(err) {
			return "", err
		}
	}
}
func extension(contentType, source string) string {
	if ext, _, err := mime.ParseMediaType(contentType); err == nil {
		switch ext {
		case "image/jpeg":
			return ".jpg"
		case "image/png":
			return ".png"
		case "image/webp":
			return ".webp"
		case "image/gif":
			return ".gif"
		case "image/svg+xml":
			return ".svg"
		case "video/mp4":
			return ".mp4"
		case "video/webm":
			return ".webm"
		case "audio/mpeg":
			return ".mp3"
		case "audio/mp4":
			return ".m4a"
		case "audio/wav", "audio/x-wav":
			return ".wav"
		case "audio/ogg":
			return ".ogg"
		case "audio/webm":
			return ".webm"
		case "application/pdf":
			return ".pdf"
		case "text/markdown":
			return ".md"
		case "text/plain":
			return ".txt"
		case "text/html":
			return ".html"
		case "text/csv":
			return ".csv"
		case "application/json":
			return ".json"
		}
	}
	ext := filepath.Ext(fileStem(source))
	if fileExtension.MatchString(ext) {
		return ext
	}
	return ""
}

func uniqueName(base string, used map[string]bool) string {
	for index := 1; ; index++ {
		candidate := base
		if index > 1 {
			candidate = fmt.Sprintf("%s-%d", base, index)
		}
		if !used[candidate] {
			used[candidate] = true
			return candidate
		}
	}
}

func createUniqueFile(directory, base, extension string) (*os.File, string, error) {
	for index := 1; ; index++ {
		name := base + extension
		if index > 1 {
			name = fmt.Sprintf("%s-%d%s", base, index, extension)
		}
		path := filepath.Join(directory, name)
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err == nil {
			return file, path, nil
		}
		if !os.IsExist(err) {
			return nil, "", err
		}
	}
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
func fileStem(source string) string {
	parsed, err := url.Parse(source)
	if err != nil {
		return "asset"
	}
	name := filepath.Base(parsed.Path)
	name = strings.TrimSuffix(name, filepath.Ext(name))
	return defaultString(name, "asset")
}
func redactURL(source string) string {
	parsed, err := url.Parse(source)
	if err != nil {
		return "<invalid media URL>"
	}
	return parsed.Scheme + "://" + parsed.Host + parsed.Path
}
func notify(progress ProgressFunc, event Progress) {
	if progress != nil {
		progress(event)
	}
}
