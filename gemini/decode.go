package gemini

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"regexp"
	"strings"
	"time"

	"github.com/Megatherium/grokslut/grok"
)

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

type citation struct {
	Marker string
	Title  string
	URL    string
}

var (
	outerFencePattern = regexp.MustCompile("(?s)^```([A-Za-z0-9_+.-]*)[ \\t]*\\r?\\n(.*)\\r?\\n```$")
	htmlTitlePattern  = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	htmlH1Pattern     = regexp.MustCompile(`(?is)<h1[^>]*>(.*?)</h1>`)
	htmlH2Pattern     = regexp.MustCompile(`(?is)<h2[^>]*>(.*?)</h2>`)
	htmlTagPattern    = regexp.MustCompile(`<[^>]+>`)

	artifactLangTypes = map[string]struct{ ext, mime string }{
		"html":       {".html", "text/html"},
		"htm":        {".html", "text/html"},
		"svg":        {".svg", "image/svg+xml"},
		"xml":        {".xml", "application/xml"},
		"json":       {".json", "application/json"},
		"css":        {".css", "text/css"},
		"js":         {".js", "text/javascript"},
		"javascript": {".js", "text/javascript"},
		"ts":         {".ts", "text/typescript"},
		"typescript": {".ts", "text/typescript"},
		"tsx":        {".tsx", "text/plain"},
		"jsx":        {".jsx", "text/plain"},
		"py":         {".py", "text/x-python"},
		"python":     {".py", "text/x-python"},
		"go":         {".go", "text/plain"},
		"golang":     {".go", "text/plain"},
		"sh":         {".sh", "text/x-shellscript"},
		"bash":       {".sh", "text/x-shellscript"},
		"zsh":        {".sh", "text/x-shellscript"},
		"shell":      {".sh", "text/x-shellscript"},
		"yaml":       {".yaml", "application/yaml"},
		"yml":        {".yaml", "application/yaml"},
		"sql":        {".sql", "text/plain"},
		"csv":        {".csv", "text/csv"},
		"md":         {".md", "text/markdown"},
		"markdown":   {".md", "text/markdown"},
	}
)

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
		fields := rawArray(entry)
		id := stringIndex(fields, 0)
		if id == "" {
			continue
		}
		result.Conversations = append(result.Conversations, grok.ConversationSummary{
			Provider:  "gemini",
			ID:        id,
			Title:     fallback(stringIndex(fields, 1), "Untitled Gemini conversation"),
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
		turn := rawArray(rawTurn)
		if turn == nil {
			continue
		}
		humanID := fallback(nestedString(turn, 0, 1), fmt.Sprintf("%s-human-%d-%d", conversationID, page, index))
		createdAt := timestampIndex(turn, 4)
		humanText := nestedString(turn, 2, 0, 0)
		attachments, assetURLs := turnAttachments(turn)
		for _, att := range attachments {
			humanText += "\n\n[Attachment: " + att.Name + "](" + att.URL + ")"
		}
		human := map[string]any{
			"provider":         "gemini",
			"responseId":       humanID,
			"parentResponseId": nestedString(turn, 1, 2),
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
		if assistant, ok := decodeAssistantTurn(turn, conversationID, humanID, createdAt, page, index); ok {
			responses = append(responses, assistant)
		}
	}
	return responses, rawString(payload[1]), nil
}

func decodeAssistantTurn(turn []json.RawMessage, conversationID, humanID, createdAt string, page, index int) (json.RawMessage, bool) {
	assistantID := nestedString(turn, 3, 0, 0, 0)
	assistantText := nestedStrings(turn, 3, 0, 0, 1)
	effectiveID := fallback(assistantID, fmt.Sprintf("%s-assistant-%d-%d", conversationID, page, index))
	var assistantAttachments []attachment
	var assistantAssetURLs []string
	var artifacts []inlineArtifact

	if cand := rawArray(nestedRaw(turn, 3, 0, 0)); len(cand) > 0 {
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
			assistantText = applyPlaceholderLinks(assistantText, cardLinks)
		}
		placeholderByID, titleByID := parseCanvasChips(extraMap["57"])
		if len(cand) > 30 && len(cand[30]) > 0 {
			canvasArts, links := parseCanvasItems(cand[30], effectiveID, len(artifacts), placeholderByID, titleByID)
			artifacts = append(artifacts, canvasArts...)
			assistantText = applyPlaceholderLinks(assistantText, links)
		}
		if len(cand) > 41 && len(cand[41]) > 0 {
			widgetArts, links := parseWidgetItems(cand[41], effectiveID, len(artifacts))
			artifacts = append(artifacts, widgetArts...)
			assistantText = applyPlaceholderLinks(assistantText, links)
		}
	}
	if assistantID == "" && assistantText == "" && len(artifacts) == 0 && len(assistantAssetURLs) == 0 {
		return nil, false
	}
	assistant := map[string]any{
		"provider":         "gemini",
		"responseId":       effectiveID,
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
	encoded, err := json.Marshal(assistant)
	return encoded, err == nil
}

func parseCandidateExtensions(cand []json.RawMessage) map[string]json.RawMessage {
	return rawMap(nestedRaw(cand, 12, 8))
}

func applyPlaceholderLinks(text string, links []placeholderLink) string {
	for _, link := range links {
		text = replacePlaceholderOrAppend(text, link.placeholder, link.markdown)
	}
	return text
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
	plan := rawArray(raw)
	if len(plan) < 2 {
		return "", ""
	}
	steps := rawArray(plan[1])
	if len(steps) == 0 {
		return "", ""
	}
	var builder strings.Builder
	builder.WriteString("### Research Plan")
	if title := stringIndex(plan, 0); title != "" {
		builder.WriteString(": ")
		builder.WriteString(title)
	}
	wroteStep := false
	for idx, rawStep := range steps {
		step := rawArray(rawStep)
		if step == nil {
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
		builder.WriteString(body)
		wroteStep = true
	}
	if !wroteStep {
		return "", ""
	}
	return fallback(nestedString(plan, 4, 0), "http://googleusercontent.com/deep_research_confirmation_content/0"), builder.String()
}

func parseActionCardMedia(raw json.RawMessage) ([]attachment, []string, []placeholderLink) {
	cards := rawArray(raw)
	var attachments []attachment
	var urls []string
	var links []placeholderLink
	for _, rawEntry := range cards {
		entry := rawArray(rawEntry)
		if len(entry) < 2 {
			continue
		}
		cardMap := rawMap(entry[1])
		if len(cardMap) == 0 {
			continue
		}
		placeholder := nestedString(entry, 0, 0)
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
			card := rawArray(cardMap[key])
			if len(card) < 2 {
				continue
			}
			att, ok := parseFileRecord(rawArray(card[1]), "Gemini media")
			if !ok {
				continue
			}
			title := fallback(stringIndex(card, 4), fallback(stringIndex(card, 2), att.Name))
			attachments = append(attachments, att)
			urls = append(urls, att.URL)
			label := title
			if strings.HasPrefix(strings.ToLower(att.MimeType), "audio/") || key == "124" {
				label = "Audio Overview: " + title
			}
			links = append(links, placeholderLink{
				placeholder: placeholder,
				markdown:    "[" + label + "](" + att.URL + ")",
			})
			break
		}
	}
	return attachments, urls, links
}

func parseCanvasChips(raw json.RawMessage) (map[string]string, map[string]string) {
	placeholderByID := map[string]string{}
	titleByID := map[string]string{}
	for _, rawEntry := range rawArray(raw) {
		entry := rawArray(rawEntry)
		if entry == nil {
			continue
		}
		placeholder := nestedString(entry, 0, 0)
		title := stringIndex(entry, 3)
		for _, id := range []string{stringIndex(entry, 1), stringIndex(entry, 2)} {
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
	var artifacts []inlineArtifact
	var links []placeholderLink
	for _, rawItem := range rawArray(raw) {
		item := rawArray(rawItem)
		if item == nil {
			continue
		}
		kind := intIndex(item, 10)
		if kind == 13 {
			// YouTube tool chip — rewrite dead placeholder to watch URL, never emit as a canvas file.
			placeholder := fallback(nestedString(item, 5, 4, 0, 0, 0), stringIndex(item, 4))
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
		if trimmed := strings.TrimSpace(rawBody); trimmed == "" || isPlaceholderURL(trimmed) {
			continue
		}
		id := stringIndex(item, 0)
		canvasUUID := fallback(stringIndex(item, 3), stringIndex(item, 9))
		title := fallback(stringIndex(item, 2), fallback(titleByID[id], fallback(titleByID[canvasUUID], "Gemini Canvas")))
		content, ext, mimeType := unwrapArtifactContent(rawBody, kind)
		if ext == ".md" {
			content = appendSources(content, parseCanvasCitations(item))
		}
		ref := fmt.Sprintf("artifact://%s/%d", assistantID, startCount+len(artifacts)+1)
		artifacts = append(artifacts, inlineArtifact{
			Ref:      ref,
			ID:       id,
			Title:    title,
			Kind:     artifactKindLabel(kind, ext),
			Filename: title + ext,
			MimeType: mimeType,
			Content:  content,
		})
		placeholder := fallback(placeholderByID[id], placeholderByID[canvasUUID])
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
	var artifacts []inlineArtifact
	var links []placeholderLink
	for _, rawItem := range rawArray(raw) {
		item := rawArray(rawItem)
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
		ref := fmt.Sprintf("artifact://%s/%d", assistantID, startCount+len(artifacts)+1)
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
		for _, rawEntry := range rawArray(meta["44"]) {
			entry := rawArray(rawEntry)
			if len(entry) < 2 {
				continue
			}
			marker := nestedString(entry, 0, 0)
			for _, rawGroup := range rawArray(entry[1]) {
				source := rawArray(nestedRaw(rawArray(rawGroup), 3, 0))
				sourceURL := stringIndex(source, 1)
				if !strings.HasPrefix(sourceURL, "http") || seen[sourceURL] {
					continue
				}
				seen[sourceURL] = true
				out = append(out, citation{
					Marker: marker,
					Title:  fallback(strings.TrimSpace(stringIndex(source, 2)), sourceURL),
					URL:    sourceURL,
				})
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
		fmt.Fprintf(&builder, "[%s](%s)", cit.Title, cit.URL)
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
		} else if (lang != "" || kind == 2) && !hasBareFenceLine(candidate) {
			inner = candidate
		}
	}
	if info, ok := artifactLangTypes[lang]; ok {
		return inner, info.ext, info.mime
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
	return strings.Join(strings.Fields(html.UnescapeString(stripped)), " ")
}

func isPlaceholderURL(value string) bool {
	return strings.HasPrefix(value, "http://googleusercontent.com/") || strings.HasPrefix(value, "https://googleusercontent.com/")
}

func parseFileRecord(record []json.RawMessage, defaultName string) (attachment, bool) {
	assetURL := pickAssetURL(record)
	if assetURL == "" {
		return attachment{}, false
	}
	return attachment{
		Name:     fallback(stringIndex(record, 2), defaultName),
		MimeType: stringIndex(record, 11),
		URL:      assetURL,
	}, true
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

func turnAttachments(turn []json.RawMessage) ([]attachment, []string) {
	var attachments []attachment
	var urls []string
	for _, rawRecord := range rawArray(nestedRaw(turn, 2, 0, 4, 0, 4)) {
		att, ok := parseFileRecord(rawArray(rawRecord), "Gemini attachment")
		if !ok {
			continue
		}
		attachments = append(attachments, att)
		urls = append(urls, att.URL)
	}
	return attachments, urls
}

func intIndex(values []json.RawMessage, index int) int {
	if index < 0 || index >= len(values) {
		return 0
	}
	var value int
	_ = json.Unmarshal(values[index], &value)
	return value
}

func nestedString(values []json.RawMessage, indexes ...int) string {
	return rawString(nestedRaw(values, indexes...))
}

func nestedRaw(values []json.RawMessage, indexes ...int) json.RawMessage {
	if len(indexes) == 0 || indexes[0] < 0 || indexes[0] >= len(values) {
		return nil
	}
	current := values[indexes[0]]
	for _, index := range indexes[1:] {
		array := rawArray(current)
		if index < 0 || index >= len(array) {
			return nil
		}
		current = array[index]
	}
	return current
}

func nestedStrings(values []json.RawMessage, indexes ...int) string {
	current := nestedRaw(values, indexes...)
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

func rawArray(raw json.RawMessage) []json.RawMessage {
	var out []json.RawMessage
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
}

func rawMap(raw json.RawMessage) map[string]json.RawMessage {
	var out map[string]json.RawMessage
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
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
