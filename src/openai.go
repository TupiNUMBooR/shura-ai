package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"mime"
	"mime/multipart"
	"net/textproto"
	"path/filepath"
	"slices"
	"strings"
	"time"

	logger "github.com/tupinumboor/go-logger"
	"go.yaml.in/yaml/v4"
)

const (
	nanoUSD       = int64(1000000000)
	imageTTL      = 30 * 24 * time.Hour
	aiCooldown    = time.Minute
	aiHTTPTimeout = 5*time.Minute + 10*time.Second
)

type openAIResult struct {
	Response      json.RawMessage `json:"response"`
	Cost          *float64        `json:"cost_usd"`
	CostBreakdown json.RawMessage `json:"cost_breakdown_usd"`
}

func paidCost(result openAIResult, where string) int64 {
	if result.Cost == nil {
		logger.Error("OpenAI cost_usd=null %s", where)
		return 0
	}
	if *result.Cost < 0 || *result.Cost > 1000000 {
		logger.Error("OpenAI invalid cost_usd=%g %s", *result.Cost, where)
		return 0
	}
	return int64(math.Round(*result.Cost * float64(nanoUSD)))
}

func (r openAIResult) toolCost(tool string) *int64 {
	var breakdown map[string]json.RawMessage
	var fee *float64
	if r.Cost == nil || *r.Cost > 1000000 || json.Unmarshal(r.CostBreakdown, &breakdown) != nil ||
		json.Unmarshal(breakdown[tool], &fee) != nil || fee == nil || *fee < 0 || *fee > *r.Cost {
		return nil
	}
	cost := int64(math.Round(*fee * float64(nanoUSD)))
	return &cost
}

func (a *app) hasCredits(ctx context.Context, user int64) (bool, error) {
	var enough bool
	err := a.db.QueryRowContext(ctx, "SELECT coalesce(sum(delta),0)>0 FROM credit_entries WHERE user_id=?", user).Scan(&enough)
	return enough, err
}

func (a *app) tryAI(user int64) (release func(), ok bool) {
	select {
	case a.aiSlots <- struct{}{}:
	default:
		return nil, false
	}
	if _, busy := a.aiUsers.LoadOrStore(user, struct{}{}); busy {
		<-a.aiSlots
		return nil, false
	}
	return func() {
		a.aiUsers.Delete(user)
		<-a.aiSlots
	}, true
}

func (a *app) prepareFile(ctx context.Context, c chatState, id, source int64, prep preparation) (bool, error) {
	file := prep.Attachments[prep.Next]
	var fileData string
	err := a.db.QueryRowContext(ctx, `SELECT part.value FROM messenger_inbox i,
		json_each(i.files_json) part WHERE i.id=? AND part.key=?`, source, file.Part).Scan(&fileData)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if errors.Is(err, sql.ErrNoRows) {
		logger.Error("Skip attachment chat=%s inbox=%d part=%s (type=%s, err=%v)", c.external, source, file.Part, file.ContentType, err)
		prep.Next++
		prep.Failures = 0
		return true, a.savePreparation(ctx, id, prep, file.Part, nil)
	}
	payload, err := base64.StdEncoding.DecodeString(fileData)
	if err != nil {
		return false, err
	}
	file, use, err := prepareAttachment(file, payload)
	if err != nil {
		logger.Error("Skip attachment chat=%s inbox=%d part=%s: %v", c.external, source, file.Part, err)
		prep.Next++
		prep.Failures = 0
		return true, a.savePreparation(ctx, id, prep, file.Part, nil)
	}
	release, ok := a.tryAI(c.user)
	if !ok {
		return false, nil
	}
	defer release()
	if enough, err := a.hasCredits(ctx, c.user); err != nil || !enough {
		return err == nil, err
	}
	pending, err := a.hasIncoming(ctx, c.id)
	if err != nil || pending {
		return pending, err
	}
	result, callErr := a.postFile(ctx, use, file, payload)
	if callErr != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var cost int64
	var transcript *transcription
	if callErr == nil && use == "image" {
		var uploaded struct {
			ID        string `json:"id"`
			FileID    string `json:"file_id"`
			ExpiresAt int64  `json:"expires_at"`
		}
		callErr = json.Unmarshal(result.Response, &uploaded)
		if uploaded.ID == "" {
			uploaded.ID = uploaded.FileID
		}
		if callErr == nil && uploaded.ID == "" {
			callErr = errors.New("upload returned no file ID")
		}
		if callErr == nil {
			if uploaded.ExpiresAt <= 0 {
				uploaded.ExpiresAt = time.Now().Add(imageTTL).Unix()
			}
			prep.Images = append(prep.Images, imageFile{ID: uploaded.ID, ExpiresAt: uploaded.ExpiresAt, Part: file.Part})
		}
	}
	if callErr == nil && use == "audio" {
		cost = paidCost(result, fmt.Sprintf("transcription input=%d", id))
		var transcribed struct {
			Text *string `json:"text"`
		}
		callErr = json.Unmarshal(result.Response, &transcribed)
		if callErr == nil && transcribed.Text == nil {
			callErr = errors.New("transcription returned no text")
		}
		if callErr == nil {
			transcript = &transcription{text: strings.TrimSpace(*transcribed.Text), cost: cost}
			if transcript.text != "" {
				prep.Transcripts++
				if prep.Text != "" {
					prep.Text += "\n"
				}
				prep.Text += transcript.text
			}
		}
	}
	if callErr != nil {
		prep.Failures++
		logger.Error("OpenAI prepare chat=%s input=%d part=%s attempt=%d: %v", c.external, id, file.Part, prep.Failures, callErr)
		attempt := prep.Failures
		if attempt >= 3 {
			prep.Next++
			prep.Failures = 0
		}
		raw, err := json.Marshal(prep)
		if err != nil {
			return false, err
		}
		return true, a.transact(save, func(tx *sql.Tx) error {
			if _, err := tx.Exec("UPDATE ai_input SET prep_json=? WHERE id=?", string(raw), id); err != nil {
				return err
			}
			if err := recordFailedCost(tx, c.user, cost); err != nil {
				return err
			}
			if attempt >= 3 {
				return say(tx, c.id, aiUnavailable)
			}
			_, err := tx.Exec("UPDATE chats SET retry_at=? WHERE id=?", now()+retryDelay(attempt), c.id)
			return err
		})
	}
	prep.Next++
	prep.Failures = 0
	err = a.savePreparation(save, id, prep, "", transcript)
	if err == nil && transcript != nil {
		a.notify()
	}
	return true, err
}

func (a *app) postFile(ctx context.Context, use string, file attachment, payload []byte) (openAIResult, error) {
	var buffer bytes.Buffer
	writer := multipart.NewWriter(&buffer)
	path := "/v1/files"
	fields := map[string]string{
		"purpose": "vision", "expires_after[anchor]": "created_at", "expires_after[seconds]": "2592000",
	}
	if use == "audio" {
		path = "/v1/audio/transcriptions"
		fields = map[string]string{"response_format": "json"}
	}
	for name, value := range fields {
		if err := writer.WriteField(name, value); err != nil {
			return openAIResult{}, err
		}
	}
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{
		"name": "file", "filename": filepath.Base(file.Filename),
	}))
	media, _, err := mime.ParseMediaType(file.ContentType)
	if err != nil {
		media = "application/octet-stream"
	}
	header.Set("Content-Type", media)
	part, err := writer.CreatePart(header)
	if err != nil {
		return openAIResult{}, err
	}
	if _, err := part.Write(payload); err != nil {
		return openAIResult{}, err
	}
	if err := writer.Close(); err != nil {
		return openAIResult{}, err
	}
	raw, _, err := a.request(ctx, aiHTTPTimeout, a.cfg.openAI, path, "", writer.FormDataContentType(), &buffer)
	var result openAIResult
	if err != nil {
		return result, openAIError(raw, err)
	}
	return result, json.Unmarshal(raw, &result)
}

type historyRow struct {
	id                 int64
	role               string
	state              string
	items              []json.RawMessage
	images             []imageFile
	attachmentNotified bool
	cost               int64
}

type aiRequest struct {
	body           []byte
	rows           []historyRow
	images         map[string]bool
	last           int64
	prepCost       int64
	includedReady  []int64
	messages       int
	newMessages    int
	newAttachments int
}

func loadAgent() (map[string]any, error) {
	raw, err := assets.ReadFile("agent.yml")
	if err != nil {
		return nil, err
	}
	var agent map[string]any
	if err := yaml.Load(raw, &agent); err != nil {
		return nil, err
	}
	if len(agent) == 0 {
		return nil, errors.New("empty agent config")
	}
	if _, err := json.Marshal(agent); err != nil {
		return nil, err
	}
	return agent, nil
}

func (a *app) buildAIRequest(ctx context.Context, c chatState) (aiRequest, error) {
	result := aiRequest{images: make(map[string]bool)}
	rows, err := a.db.QueryContext(ctx, `SELECT id,role,state,input_json,prep_json,cost_nano
		FROM ai_input WHERE chat_id=? AND dialog_no=?
		AND state IN ('ready','in_history') ORDER BY id DESC`, c.id, c.dialog)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	var size int64
	contextChanged := false
	for rows.Next() {
		var row historyRow
		var raw, prepared []byte
		if err := rows.Scan(&row.id, &row.role, &row.state, &raw, &prepared, &row.cost); err != nil {
			return result, err
		}
		if size+int64(len(raw)) > a.cfg.contextBytes {
			contextChanged = true
			break
		}
		size += int64(len(raw))
		if err := json.Unmarshal(raw, &row.items); err != nil {
			return result, err
		}
		if row.role == "user" {
			var prep preparation
			if err := json.Unmarshal(prepared, &prep); err != nil {
				return result, err
			}
			row.images = prep.Images
			row.attachmentNotified = prep.AttachmentNotified
			for _, image := range row.images {
				if image.ExpiresAt <= time.Now().Unix() {
					contextChanged = true
				}
			}
			items, imageCount, err := filterImages(row.items, row.images, result.images)
			if err != nil {
				return result, err
			}
			row.items = items
			if row.state == "ready" && len(items) > 0 {
				result.newAttachments += imageCount + prep.Transcripts
			}
		}
		if row.state == "ready" && len(row.items) > 0 {
			result.includedReady = append(result.includedReady, row.id)
			result.prepCost += row.cost
			if result.last == 0 {
				result.last = row.id
			}
		}
		result.rows = append(result.rows, row)
	}
	if err := rows.Err(); err != nil || result.last == 0 {
		return result, err
	}
	var items []json.RawMessage
	for index := len(result.rows) - 1; index >= 0; index-- {
		row := result.rows[index]
		for _, item := range row.items {
			if row.role == "assistant" {
				var header struct {
					Type      string `json:"type"`
					Encrypted string `json:"encrypted_content"`
				}
				if err := json.Unmarshal(item, &header); err != nil {
					return result, err
				}
				if header.Type == "reasoning" && (contextChanged || header.Encrypted == "") {
					continue
				}
				if header.Type == "message" {
					result.messages++
				}
			} else {
				result.messages++
				if row.state == "ready" {
					result.newMessages++
				}
			}
			items = append(items, item)
		}
	}
	agent := maps.Clone(a.agent)
	agent["input"] = items
	agent["include"] = []string{"reasoning.encrypted_content"}
	result.body, err = json.Marshal(agent)
	return result, err
}

func filterImages(items []json.RawMessage, images []imageFile, used map[string]bool) ([]json.RawMessage, int, error) {
	if len(images) == 0 {
		return items, 0, nil
	}
	count := 0
	expired := make(map[string]bool, len(images))
	for _, image := range images {
		expired[image.ID] = image.ExpiresAt <= time.Now().Unix()
	}
	filtered := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		var message struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(item, &message); err != nil {
			return nil, 0, err
		}
		var parts []json.RawMessage
		if len(message.Content) == 0 || message.Content[0] != '[' {
			filtered = append(filtered, item)
			continue
		}
		if err := json.Unmarshal(message.Content, &parts); err != nil {
			return nil, 0, err
		}
		available := parts[:0]
		for _, part := range parts {
			var p struct {
				Type   string `json:"type"`
				File   string `json:"file_id"`
				Detail string `json:"detail"`
			}
			if err := json.Unmarshal(part, &p); err != nil {
				return nil, 0, err
			}
			if p.Type == "input_image" {
				if expired[p.File] {
					continue
				}
				used[p.File] = true
				count++
				if p.Detail == "" {
					var image map[string]json.RawMessage
					if err := json.Unmarshal(part, &image); err != nil {
						return nil, 0, err
					}
					image["detail"] = json.RawMessage(`"auto"`)
					var err error
					part, err = json.Marshal(image)
					if err != nil {
						return nil, 0, err
					}
				}
			}
			available = append(available, part)
		}
		if len(available) > 0 {
			raw, err := json.Marshal(map[string]any{"role": message.Role, "content": available})
			if err != nil {
				return nil, 0, err
			}
			filtered = append(filtered, raw)
		}
	}
	return filtered, count, nil
}

func (a *app) generate(ctx context.Context, c chatState) (bool, error) {
	request, err := a.buildAIRequest(ctx, c)
	if err != nil {
		return false, err
	}
	if request.last == 0 {
		return false, a.transact(ctx, func(tx *sql.Tx) error {
			if err := settleReadyInputs(tx, c, request.includedReady); err != nil {
				return err
			}
			_, err := tx.Exec("UPDATE chats SET armed=0,no_credit_notice=0 WHERE id=?", c.id)
			return err
		})
	}
	release, ok := a.tryAI(c.user)
	if !ok {
		return false, nil
	}
	defer release()
	if enough, err := a.hasCredits(ctx, c.user); err != nil || !enough {
		return err == nil, err
	}
	started, err := a.db.ExecContext(ctx, `UPDATE chats SET generating_at=? WHERE id=?
		AND NOT EXISTS(SELECT 1 FROM messenger_inbox WHERE chat_id=? AND
			processed_at IS NULL AND event_type='message_received')`, now(), c.id, c.id)
	if err != nil {
		return false, err
	}
	count, err := started.RowsAffected()
	if err != nil || count == 0 {
		return err == nil, err
	}
	logger.Info("AI %d started chat=%s messages_total=%d messages_new=%d attachments_new=%d",
		request.last, c.external, request.messages, request.newMessages, request.newAttachments)
	typing, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(3 * time.Second)
		defer tick.Stop()
		for typing.Err() == nil {
			a.chatAction(typing, c.external, "typing")
			select {
			case <-typing.Done():
			case <-tick.C:
			}
		}
	}()
	raw, status, callErr := a.request(ctx, aiHTTPTimeout, a.cfg.openAI, "/v1/responses", "",
		"application/json", bytes.NewReader(request.body))
	stop()
	<-done
	if callErr != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if callErr != nil && status >= 400 && status < 500 && len(request.images) != 0 && badImage(raw) {
		logger.Error("OpenAI unavailable image chat=%s input=%d: %v", c.external, request.last, openAIError(raw, callErr))
		return true, a.expireImages(save, c, request, raw)
	}
	var cost int64
	var output aiOutput
	if callErr == nil {
		var result openAIResult
		callErr = json.Unmarshal(raw, &result)
		if callErr == nil {
			cost = paidCost(result, fmt.Sprintf("response input=%d", request.last))
			output, callErr = readAIOutput(result.Response)
			output.webSearchCost = result.toolCost("web_search")
			output.imageCost = result.toolCost("image_generation")
		}
	}
	if callErr != nil {
		return true, a.generationFailed(save, c, request.last, cost, openAIError(raw, callErr))
	}
	return true, a.finishGeneration(save, c, request, output, cost)
}

func openAIError(raw []byte, cause error) error {
	var payload struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(raw, &payload) != nil || len(payload.Error) == 0 {
		return cause
	}
	var detail struct {
		Code    string `json:"code"`
		Param   string `json:"param"`
		Message string `json:"message"`
	}
	if json.Unmarshal(payload.Error, &detail) != nil {
		if json.Unmarshal(payload.Error, &detail.Code) != nil {
			return cause
		}
	}
	var fields []string
	for _, field := range []struct{ key, value string }{
		{"error.code", detail.Code}, {"error.param", detail.Param}, {"error.message", detail.Message},
	} {
		if field.value == "" {
			continue
		}
		value := []rune(field.value)
		if len(value) > 400 {
			value = append(value[:400], '…')
		}
		fields = append(fields, fmt.Sprintf("%s=%q", field.key, string(value)))
	}
	if len(fields) == 0 {
		return cause
	}
	return fmt.Errorf("%w %s", cause, strings.Join(fields, " "))
}

type aiOutput struct {
	items         []json.RawMessage
	text          string
	files         []outgoingFile
	webSearch     bool
	webSearchCost *int64
	imageCost     *int64
}

func readAIOutput(raw []byte) (aiOutput, error) {
	var response struct {
		Status string            `json:"status"`
		Output []json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return aiOutput{}, err
	}
	if response.Status != "completed" {
		return aiOutput{}, fmt.Errorf("OpenAI response status %q", response.Status)
	}
	output := aiOutput{items: response.Output}
	var text []string
	for _, rawItem := range response.Output {
		var item struct {
			Type    string          `json:"type"`
			Result  json.RawMessage `json:"result"`
			Content []struct {
				Type        string        `json:"type"`
				Text        string        `json:"text"`
				Refusal     string        `json:"refusal"`
				Annotations []webCitation `json:"annotations"`
			} `json:"content"`
		}
		if err := json.Unmarshal(rawItem, &item); err != nil {
			return aiOutput{}, err
		}
		if item.Type == "web_search_call" {
			output.webSearch = true
		}
		if item.Type == "image_generation_call" && len(item.Result) != 0 {
			var data []byte
			if err := json.Unmarshal(item.Result, &data); err != nil {
				return aiOutput{}, fmt.Errorf("decode generated image: %w", err)
			}
			if len(data) == 0 {
				continue
			}
			file, err := normalizeVisionImage(attachment{}, data)
			if err != nil {
				return aiOutput{}, fmt.Errorf("read generated image: %w", err)
			}
			output.files = append(output.files, outgoingFile{
				Filename: file.Filename, ContentType: file.ContentType, Data: data,
			})
		}
		if item.Type != "message" {
			continue
		}
		for _, part := range item.Content {
			switch part.Type {
			case "output_text":
				text = append(text, citeWebSources(part.Text, part.Annotations))
			case "refusal":
				text = append(text, part.Refusal)
			}
		}
	}
	output.text = strings.Join(text, "\n")
	if len(output.files) != 0 {
		// Image bytes belong to the outbox. Keep a text turn for subsequent Responses requests.
		historyText := strings.TrimSpace(output.text)
		if historyText == "" {
			historyText = "Я отправила изображение."
		}
		history, err := json.Marshal(map[string]string{"type": "message", "role": "assistant", "content": historyText})
		if err != nil {
			return aiOutput{}, err
		}
		output.items = []json.RawMessage{history}
	} else if strings.TrimSpace(output.text) == "" {
		return aiOutput{}, errors.New("OpenAI response has no text or image")
	}
	return output, nil
}

type webCitation struct {
	Type string `json:"type"`
	URL  string `json:"url"`
	End  int    `json:"end_index"`
}

func citeWebSources(text string, citations []webCitation) string {
	if len(citations) == 0 || strings.TrimSpace(text) == "" {
		return text
	}
	chars := []rune(text)
	at := make(map[int][]string)
	for _, citation := range citations {
		if citation.Type != "url_citation" || !isWebURL(citation.URL) ||
			strings.ContainsAny(citation.URL, " \t\r\n") || strings.Contains(text, "("+citation.URL+")") {
			continue
		}
		end := citation.End
		if end <= 0 || end > len(chars) {
			end = len(chars)
		}
		if !slices.Contains(at[end], citation.URL) {
			at[end] = append(at[end], citation.URL)
		}
	}
	if len(at) == 0 {
		return text
	}
	positions := make([]int, 0, len(at))
	for end := range at {
		positions = append(positions, end)
	}
	slices.Sort(positions)
	var result strings.Builder
	start := 0
	for _, end := range positions {
		result.WriteString(string(chars[start:end]))
		for _, link := range at[end] {
			result.WriteString(" (")
			result.WriteString(link)
			result.WriteByte(')')
		}
		start = end
	}
	result.WriteString(string(chars[start:]))
	return result.String()
}

func badImage(raw []byte) bool {
	body := strings.ToLower(string(raw))
	if strings.Contains(body, "expected image type to be a supported format") {
		return true
	}
	for _, code := range []string{"image_file_not_found", "file_not_found", "invalid_image",
		"image_parse_error", "expired_file", "unrecognized_file_id", "unsupported_image", "image_too_large"} {
		if strings.Contains(body, code) {
			return true
		}
	}
	return (strings.Contains(body, "image") || strings.Contains(body, "file-")) &&
		(strings.Contains(body, "expired") || strings.Contains(body, "not found") || strings.Contains(body, "no such file"))
}

func (a *app) expireImages(ctx context.Context, c chatState, request aiRequest, raw []byte) error {
	missing := make(map[string]bool)
	for id := range request.images {
		if bytes.Contains(raw, []byte(id)) {
			missing[id] = true
		}
	}
	if len(missing) == 0 {
		missing = request.images
	}
	return a.transact(ctx, func(tx *sql.Tx) error {
		notify := false
		for _, row := range request.rows {
			changed := false
			for i := range row.images {
				if missing[row.images[i].ID] && row.images[i].ExpiresAt != 0 {
					row.images[i].ExpiresAt = 0
					changed = true
					if row.state == "ready" && row.images[i].Part != "" {
						if err := removeInboxAttachment(tx, row.id, row.images[i].Part); err != nil {
							return err
						}
					}
				}
			}
			if changed {
				raw, err := json.Marshal(row.images)
				if err != nil {
					return err
				}
				if _, err := tx.Exec("UPDATE ai_input SET prep_json=json_set(prep_json,'$.images',json(?)) WHERE id=?",
					string(raw), row.id); err != nil {
					return err
				}
				if row.state == "ready" && !row.attachmentNotified {
					if _, err := tx.Exec(`UPDATE ai_input SET prep_json=json_set(prep_json,'$.attachment_notified',json('true'))
						WHERE id=?`, row.id); err != nil {
						return err
					}
					notify = true
				}
			}
		}
		if notify {
			if err := say(tx, c.id, unsupportedAttachment); err != nil {
				return err
			}
		}
		_, err := tx.Exec("UPDATE chats SET generating_at=NULL WHERE id=?", c.id)
		return err
	})
}

func recordFailedCost(tx *sql.Tx, user, cost int64) error {
	if cost == 0 {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO credit_entries(user_id,kind,source_key,delta,cost_nano,created_at)
		VALUES(?,'ai_failed',?,0,?,?)`, user, rand.Text(), cost, now())
	return err
}

func settleReadyInputs(tx *sql.Tx, c chatState, included []int64) error {
	if len(included) > 0 {
		ids, err := json.Marshal(included)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE ai_input SET state='in_history'
			WHERE chat_id=? AND dialog_no=? AND state='ready'
			AND id IN (SELECT value FROM json_each(?))`, c.id, c.dialog, string(ids)); err != nil {
			return err
		}
	}
	var skippedCost int64
	if err := tx.QueryRow(`SELECT coalesce(sum(cost_nano),0) FROM ai_input
		WHERE chat_id=? AND dialog_no=? AND state='ready'`, c.id, c.dialog).Scan(&skippedCost); err != nil {
		return err
	}
	if err := recordFailedCost(tx, c.user, skippedCost); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE ai_input SET state='skipped' WHERE chat_id=? AND dialog_no=? AND state='ready'`,
		c.id, c.dialog)
	return err
}

func (a *app) generationFailed(ctx context.Context, c chatState, last, cost int64, failure error) error {
	attempt := c.failures + 1
	logger.Error("OpenAI answer chat=%s input=%d attempt=%d: %v", c.external, last, attempt, failure)
	defer a.notify()
	return a.transact(ctx, func(tx *sql.Tx) error {
		if err := recordFailedCost(tx, c.user, cost); err != nil {
			return err
		}
		if attempt < 3 {
			_, err := tx.Exec("UPDATE chats SET ai_failures=?,retry_at=?,generating_at=NULL WHERE id=?",
				attempt, now()+retryDelay(attempt), c.id)
			return err
		}
		var resetWaiting bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM messenger_inbox WHERE chat_id=? AND processed_at IS NULL
			AND event_type='message_received' AND trim(json_extract(CAST(raw_json AS TEXT),'$.text'))='/reset')`,
			c.id).Scan(&resetWaiting); err != nil {
			return err
		}
		if resetWaiting {
			_, err := tx.Exec("UPDATE chats SET generating_at=NULL WHERE id=?", c.id)
			return err
		}
		var prepCost int64
		if err := tx.QueryRow(`SELECT coalesce(sum(cost_nano),0) FROM ai_input WHERE
			chat_id=? AND dialog_no=? AND state='ready'`, c.id, c.dialog).Scan(&prepCost); err != nil {
			return err
		}
		if err := recordFailedCost(tx, c.user, prepCost); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE ai_input SET cost_nano=0 WHERE chat_id=? AND dialog_no=? AND state='ready'`,
			c.id, c.dialog); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE chats SET ai_failures=0,retry_at=?,armed=0,generating_at=NULL
			WHERE id=?`, now()+aiCooldown.Milliseconds(), c.id); err != nil {
			return err
		}
		return say(tx, c.id, aiUnavailable)
	})
}

func (a *app) finishGeneration(ctx context.Context, c chatState, req aiRequest, output aiOutput, cost int64) error {
	raw, err := json.Marshal(output.items)
	if err != nil {
		return err
	}
	total := cost + req.prepCost
	credits := a.creditsForCost(total)
	err = a.transact(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO ai_input(chat_id,dialog_no,reply_to_ai_input_id,
			role,state,input_json,cost_nano,created_at) VALUES(?,?,?,'assistant','in_history',?,?,?)`,
			c.id, c.dialog, req.last, raw, cost, now()); err != nil {
			return err
		}
		if err := settleReadyInputs(tx, c, req.includedReady); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO credit_entries(user_id,kind,source_key,delta,cost_nano,created_at)
			VALUES(?,'ai',?,?,?,?)`, c.user, fmt.Sprint(req.last), -credits, total, now()); err != nil {
			return err
		}
		current, err := balance(tx, c.user)
		if err != nil {
			return err
		}
		text := output.text
		if a.cfg.showCredits {
			if strings.TrimSpace(text) != "" {
				text += "\n\n"
			}
			text += a.generationCharges(output, cost, req.prepCost, current)
		}
		if err := enqueue(tx, c.id, outgoingMessage{Text: text, TextFormat: "markdown", Files: output.files}); err != nil {
			return err
		}
		if current <= 0 {
			if err := say(tx, c.id, noCredits); err != nil {
				return err
			}
		}
		_, err = tx.Exec(`UPDATE chats SET generating_at=NULL,ai_failures=0,retry_at=0,
			armed=0,no_credit_notice=? WHERE id=?`, current <= 0, c.id)
		return err
	})
	if err == nil {
		logger.Info("AI %d completed: %d credits, $%.9f", req.last, credits, float64(total)/float64(nanoUSD))
		a.notify()
	}
	return err
}

func (a *app) generationCharges(output aiOutput, cost, prepCost, balance int64) string {
	tools := []struct {
		label string
		cost  *int64
		used  bool
	}{
		{"🎨 Генерация картинки", output.imageCost, output.imageCost != nil || len(output.files) != 0},
		{"🔎 Веб-поиск", output.webSearchCost, output.webSearchCost != nil || output.webSearch},
	}
	remainder, complete := cost, true
	for i := range tools {
		tool := &tools[i]
		if !tool.used {
			continue
		}
		if tool.cost == nil || *tool.cost > remainder {
			tool.cost = nil
			complete = false
			continue
		}
		remainder -= *tool.cost
	}

	var lines []string
	var subtotal int64
	addCharge := func(label string, cost int64) {
		// Round the cumulative total so the displayed charges sum to the actual debit.
		before := a.creditsForCost(subtotal)
		subtotal += cost
		lines = append(lines, label+": "+creditAmount(a.creditsForCost(subtotal)-before))
	}
	if complete {
		addCharge("💬 Генерация текста", remainder)
	} else {
		addCharge("Списано без разбивки", remainder)
	}
	for _, tool := range tools {
		if !tool.used {
			continue
		}
		if tool.cost == nil {
			lines = append(lines, tool.label+": стоимость недоступна")
			continue
		}
		addCharge(tool.label, *tool.cost)
	}
	if prepCost > 0 {
		addCharge("Подготовка вложений", prepCost)
	}
	lines = append(lines, fmt.Sprintf("💜 Осталось: %d", balance))
	return strings.Join(lines, "\n")
}

func (a *app) creditsForCost(cost int64) int64 {
	return (cost/nanoUSD)*a.cfg.creditsPerUSD +
		((cost%nanoUSD)*a.cfg.creditsPerUSD+nanoUSD-1)/nanoUSD
}

func creditAmount(credits int64) string {
	noun := "кредитов"
	if credits%100 < 11 || credits%100 > 14 {
		switch credits % 10 {
		case 1:
			noun = "кредит"
		case 2, 3, 4:
			noun = "кредита"
		}
	}
	return fmt.Sprintf("%d %s", credits, noun)
}
