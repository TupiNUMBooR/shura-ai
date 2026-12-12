package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type testPlatform struct {
	mu       sync.Mutex
	messages map[string][]string
	seen     int
	typing   int
}

func (p *testPlatform) serve(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case r.URL.Path == "/v1/messages":
		var message outgoingMessage
		if json.NewDecoder(r.Body).Decode(&message) != nil || r.Header.Get("Idempotency-Key") == "" {
			w.WriteHeader(400)
			return
		}
		if p.messages == nil {
			p.messages = make(map[string][]string)
		}
		p.messages[message.ChatID] = append(p.messages[message.ChatID], message.Text)
		w.WriteHeader(201)
		fmt.Fprint(w, `{"message_ids":["delivered"]}`)
	case strings.HasSuffix(r.URL.Path, "/seen"):
		p.seen++
		w.WriteHeader(204)
	case strings.HasSuffix(r.URL.Path, "/typing"):
		p.typing++
		w.WriteHeader(204)
	default:
		w.WriteHeader(204)
	}
}

func (p *testPlatform) text(chat string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Join(p.messages[chat], "|")
}

func testApp(t *testing.T, gateway http.HandlerFunc, platform http.HandlerFunc) (*app, *httptest.Server) {
	t.Helper()
	agent, err := loadAgent()
	if err != nil {
		t.Fatal(err)
	}
	packages, err := loadCreditPackages()
	if err != nil {
		t.Fatal(err)
	}
	db, err := openStore(filepath.Join(t.TempDir(), "shura.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	upstream := httptest.NewServer(gateway)
	t.Cleanup(upstream.Close)
	messenger := httptest.NewServer(platform)
	t.Cleanup(messenger.Close)
	a := &app{
		agent:    agent,
		packages: packages,
		cfg: config{gatewayID: "max-main", messenger: messenger.URL, openAI: upstream.URL,
			yookassa: upstream.URL, npd: upstream.URL, shop: true, welcomeCredits: 1000,
			creditsPerUSD: 100000, contextBytes: 256000},
		db: db, client: http.DefaultClient, aiSlots: make(chan struct{}, 4), wake: make(chan struct{}, 1),
	}
	server := httptest.NewServer(a.routes())
	t.Cleanup(server.Close)
	return a, server
}

func startWorkers(t *testing.T, a *app) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.work(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })
}

func await(t *testing.T, description string, ready func() bool) {
	t.Helper()
	until := time.Now().Add(8 * time.Second)
	for time.Now().Before(until) {
		if ready() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

func post(t *testing.T, endpoint, contentType string, body io.Reader, status int) {
	t.Helper()
	resp, err := http.Post(endpoint, contentType, body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != status {
		data, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST %s: %d, want %d: %s", endpoint, resp.StatusCode, status, data)
	}
}

func sendEvent(t *testing.T, server *httptest.Server, e event) {
	t.Helper()
	e.GatewayID = "max-main"
	if e.Type == "" {
		e.Type = "message_received"
		e.ChatType = "dialog"
		e.MessageID = e.EventID
	}
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	post(t, server.URL+"/v1/events/messenger", "application/json", bytes.NewReader(raw), 204)
}

func aiResponse(w http.ResponseWriter, text, cost string) {
	fmt.Fprintf(w, `{"response":{"status":"completed","output":[
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]}]},"cost_usd":%s}`, text, cost)
}

func scalar(t *testing.T, a *app, query string, args ...any) int64 {
	t.Helper()
	var value int64
	if err := a.db.QueryRow(query, args...).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestWelcomeCreditsApplyOncePerUser(t *testing.T) {
	var p testPlatform
	a, _ := testApp(t, p.serve, p.serve)
	createChat := func(user, chat string) {
		t.Helper()
		if err := a.transact(t.Context(), func(tx *sql.Tx) error {
			_, err := a.ensureChat(tx, event{GatewayID: a.cfg.gatewayID, UserID: user, ChatID: chat})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	a.cfg.welcomeCredits = 0
	createChat("first", "chat-1")
	a.cfg.welcomeCredits = 2500
	createChat("first", "chat-2")
	createChat("second", "chat-3")
	if first := scalar(t, a, "SELECT sum(delta) FROM credit_entries WHERE user_id=1"); first != 0 {
		t.Fatalf("existing user received a second welcome grant: %d", first)
	}
	if second := scalar(t, a, "SELECT sum(delta) FROM credit_entries WHERE user_id=2"); second != 2500 {
		t.Fatalf("new user received %d credits, want 2500", second)
	}
}

func TestMultipartAndNullCost(t *testing.T) {
	var p testPlatform
	var transcriptions, responses atomic.Int32
	a, server := testApp(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/audio/transcriptions":
			transcriptions.Add(1)
			file, header, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			defer file.Close()
			if header.Filename != "audio.ogg" || header.Header.Get("Content-Type") != "audio/ogg" {
				t.Errorf("incorrect OGG filename or MIME: %q %q", header.Filename, header.Header.Get("Content-Type"))
			}
			raw, _ := io.ReadAll(file)
			if string(raw) != "voice-bytes" {
				t.Errorf("incorrect voice bytes: %q", raw)
			}
			fmt.Fprint(w, `{"response":{"text":"голос"},"cost_usd":0.000012}`)
		case "/v1/responses":
			responses.Add(1)
			raw, _ := io.ReadAll(r.Body)
			if !bytes.Contains(raw, []byte("голос")) {
				t.Error("transcription missing from AI input")
			}
			aiResponse(w, "готово", "null")
		default:
			w.WriteHeader(404)
		}
	}, p.serve)
	startWorkers(t, a)
	var body bytes.Buffer
	mp := multipart.NewWriter(&body)
	_ = mp.WriteField("event", `{"type":"message_received","gateway_id":"max-main","event_id":"voice",
		"chat_id":"chat","user_id":"user","chat_type":"dialog","message_id":"voice",
		"attachments":[{"part":"file_1","filename":"voice","content_type":"application/ogg"}]}`)
	file, _ := mp.CreateFormFile("file_1", "voice")
	_, _ = file.Write([]byte("voice-bytes"))
	_ = mp.Close()
	for range 2 {
		post(t, server.URL+"/v1/events/messenger", mp.FormDataContentType(), bytes.NewReader(body.Bytes()), 204)
	}
	await(t, "transcript and reply", func() bool {
		return p.text("chat") == "🎙️ Я услышала:\n\n«голос»|готово"
	})
	if got := scalar(t, a, "SELECT sum(delta) FROM credit_entries"); got != 998 {
		t.Fatalf("balance=%d, want 998", got)
	}
	if transcriptions.Load() != 1 || responses.Load() != 1 || scalar(t, a, "SELECT count(*) FROM messenger_inbox") != 1 {
		t.Fatal("duplicate callback repeated work")
	}
	if scalar(t, a, "SELECT delta FROM credit_entries WHERE kind='transcription'") != -2 ||
		scalar(t, a, "SELECT delta FROM credit_entries WHERE kind='ai'") != 0 {
		t.Fatal("transcription must be charged once even when the answer has unknown cost")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.seen != 1 {
		t.Fatalf("seen=%d, want 1", p.seen)
	}
}

func sendVoice(t *testing.T, server *httptest.Server, count int) {
	t.Helper()
	e := event{Type: "message_received", GatewayID: "max-main", EventID: "voice",
		ChatID: "chat", ChatType: "dialog", UserID: "user", MessageID: "voice"}
	var body bytes.Buffer
	mp := multipart.NewWriter(&body)
	for i := range count {
		part := fmt.Sprintf("file_%d", i+1)
		e.Attachments = append(e.Attachments, attachment{Part: part, Filename: "voice.ogg", ContentType: "audio/ogg"})
		file, err := mp.CreateFormFile(part, "voice.ogg")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(file, "voice-bytes"); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	if err := mp.WriteField("event", string(raw)); err != nil {
		t.Fatal(err)
	}
	if err := mp.Close(); err != nil {
		t.Fatal(err)
	}
	post(t, server.URL+"/v1/events/messenger", mp.FormDataContentType(), &body, 204)
}

func TestAudioAndAnswerChargeSeparately(t *testing.T) {
	var p testPlatform
	answerStarted, finishAnswer := make(chan struct{}), make(chan struct{})
	a, server := testApp(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/audio/transcriptions" {
			fmt.Fprint(w, `{"response":{"text":"голос"},"cost_usd":0.00015}`)
			return
		}
		close(answerStarted)
		select {
		case <-finishAnswer:
			aiResponse(w, "ответ", "0.00022")
		case <-r.Context().Done():
		}
	}, p.serve)
	a.cfg.showCredits = true
	a.cfg.welcomeCredits = 837
	startWorkers(t, a)
	var release sync.Once
	defer release.Do(func() { close(finishAnswer) })
	sendVoice(t, server, 1)
	select {
	case <-answerStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("answer did not start")
	}
	const heard = "🎙️ Я услышала:\n\n«голос»\n\n💜 Списано за расшифровку: 15 кредитов"
	await(t, "transcription receipt before answer", func() bool { return p.text("chat") == heard })
	if scalar(t, a, "SELECT sum(delta) FROM credit_entries") != 822 {
		t.Fatal("only the transcription should be paid while generating the answer")
	}
	release.Do(func() { close(finishAnswer) })
	await(t, "separate answer charge", func() bool {
		return p.text("chat") == heard+"|ответ\n\n💬 Генерация текста: 22 кредита\n💜 Осталось: 800"
	})
	if scalar(t, a, "SELECT sum(delta) FROM credit_entries") != 800 {
		t.Fatal("the answer charged for the transcription again")
	}
}

func TestResetPreservesTranscriptionCharge(t *testing.T) {
	var p testPlatform
	started, released := make(chan struct{}), make(chan struct{})
	a, server := testApp(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			t.Error("OpenAI answer ran after queued reset")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		close(started)
		select {
		case <-released:
			fmt.Fprint(w, `{"response":{"text":"голос"},"cost_usd":0.00015}`)
		case <-r.Context().Done():
		}
	}, p.serve)
	startWorkers(t, a)
	sendVoice(t, server, 1)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("transcription did not start")
	}
	sendEvent(t, server, event{EventID: "reset", ChatID: "chat", UserID: "user", Text: "/reset"})
	close(released)
	await(t, "transcript then reset", func() bool {
		return p.text("chat") == "🎙️ Я услышала:\n\n«голос»|Начали новый диалог 💜"
	})
	if scalar(t, a, "SELECT sum(delta) FROM credit_entries") != 985 ||
		scalar(t, a, "SELECT count(*) FROM credit_entries WHERE kind='transcription'") != 1 {
		t.Fatal("reset refunded or duplicated the completed transcription charge")
	}
}

func TestTranscriptionChecksBalanceBeforeNextAttachment(t *testing.T) {
	var p testPlatform
	var calls atomic.Int32
	a, server := testApp(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" || calls.Add(1) != 1 {
			t.Errorf("unexpected OpenAI call after balance ran out: %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, `{"response":{"text":"первое"},"cost_usd":0.00001}`)
	}, p.serve)
	a.cfg.welcomeCredits = 1
	startWorkers(t, a)
	sendVoice(t, server, 2)
	await(t, "transcript and no-credit notice", func() bool {
		return p.text("chat") == "🎙️ Я услышала:\n\n«первое»|"+noCredits
	})
	if calls.Load() != 1 || scalar(t, a, "SELECT sum(delta) FROM credit_entries") != 0 {
		t.Fatal("balance allowed more paid AI work")
	}
}

func TestWebSearchCitationsAndHistory(t *testing.T) {
	var p testPlatform
	var calls atomic.Int32
	a, server := testApp(t, func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Input []struct {
				Type    string          `json:"type"`
				Content json.RawMessage `json:"content"`
			} `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode Responses payload: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch calls.Add(1) {
		case 1:
			fmt.Fprint(w, `{"response":{"status":"completed","output":[
				{"type":"web_search_call","id":"ws-test","status":"completed","action":{"type":"search","query":"snow"}},
				{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Снег выпал. Дороги открыты.","annotations":[
					{"type":"url_citation","end_index":11,"url":"https://example.test/snow"},
					{"type":"url_citation","end_index":11,"url":"https://example.test/snow"},
					{"type":"url_citation","end_index":11,"url":"file:///invalid"}
				]}]}]},"cost_usd":0.01002,"cost_breakdown_usd":{"web_search":0.01}}`)
		case 2:
			if len(request.Input) != 4 || request.Input[1].Type != "web_search_call" ||
				request.Input[2].Type != "message" ||
				!bytes.Contains(request.Input[2].Content, []byte(`"text":"Снег выпал. Дороги открыты."`)) {
				t.Errorf("follow-up lost or rewrote search history: %+v", request.Input)
			}
			aiResponse(w, "Продолжаем.", "0")
		case 3:
			fmt.Fprint(w, `{"response":{"status":"completed","output":[{"type":"web_search_call"},
				{"type":"message","content":[{"type":"output_text","text":"Проверила."}]}]},"cost_usd":0.01002}`)
		default:
			t.Error("unexpected extra Responses call")
			w.WriteHeader(http.StatusBadRequest)
		}
	}, p.serve)
	a.cfg.welcomeCredits = 2000
	a.cfg.creditsPerUSD = 101
	a.cfg.showCredits = true
	startWorkers(t, a)
	sendEvent(t, server, event{EventID: "search", ChatID: "chat", UserID: "user", Text: "Проверь погоду"})
	const answer = "Снег выпал. (https://example.test/snow) Дороги открыты.\n\n💬 Генерация текста: 1 кредит\n🔎 Веб-поиск: 1 кредит\n💜 Осталось: 1998"
	await(t, "answer with citation and search credits", func() bool { return p.text("chat") == answer })
	if got := scalar(t, a, `SELECT count(*) FROM messenger_outbox
		WHERE json_extract(CAST(body AS TEXT),'$.text_format')='markdown'`); got != 1 {
		t.Fatalf("Markdown replies in the outbox = %d, want 1", got)
	}
	if got := scalar(t, a, "SELECT sum(delta) FROM credit_entries"); got != 1998 {
		t.Fatalf("balance after paid web search = %d, want 1998", got)
	}
	sendEvent(t, server, event{EventID: "follow-up", ChatID: "chat", UserID: "user", Text: "А дороги?"})
	const followUp = "Продолжаем.\n\n💬 Генерация текста: 0 кредитов\n💜 Осталось: 1998"
	await(t, "follow-up without a new search", func() bool { return p.text("chat") == answer+"|"+followUp })
	sendEvent(t, server, event{EventID: "search-again", ChatID: "chat", UserID: "user", Text: "Проверь снова"})
	await(t, "search without a cost breakdown", func() bool {
		return p.text("chat") == answer+"|"+followUp+"|Проверила.\n\nСписано без разбивки: 2 кредита\n🔎 Веб-поиск: стоимость недоступна\n💜 Осталось: 1996"
	})
}

func TestGeneratedImageIsSentAsAttachment(t *testing.T) {
	var p testPlatform
	var calls, sends atomic.Int32
	keys := make(chan string, 4)
	png := testPNG(t)
	const caption = "💬 Генерация текста: 11 кредитов\n🎨 Генерация картинки: 199 кредитов\n💜 Осталось: 790"
	a, server := testApp(t, func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil || r.URL.Path != "/v1/responses" {
			t.Errorf("unexpected OpenAI request: %s %v", r.URL.Path, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch calls.Add(1) {
		case 1:
			if !bytes.Contains(raw, []byte(`{"model":"gpt-image-2.5-sunburst","quality":"low","type":"image_generation"}`)) {
				t.Error("the agent did not request the configured image tool")
			}
			fmt.Fprintf(w, `{"response":{"status":"completed","output":[
				{"type":"image_generation_call","status":"completed","result":%q}]},"cost_usd":0.0021,
				"cost_breakdown_usd":{"image_generation":0.001995}}`,
				base64.StdEncoding.EncodeToString(png))
		case 2:
			if bytes.Contains(raw, []byte(base64.StdEncoding.EncodeToString(png))) ||
				!bytes.Contains(raw, []byte("Я отправила изображение.")) {
				t.Error("the follow-up should keep only the text record of the generated image")
			}
			aiResponse(w, "Продолжаем.", "0")
		default:
			t.Error("unexpected additional generation")
			w.WriteHeader(http.StatusBadRequest)
		}
	}, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
			p.serve(w, r)
			return
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parse outgoing image: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var meta struct {
			ChatID      string       `json:"chat_id"`
			Text        string       `json:"text"`
			Attachments []attachment `json:"attachments"`
		}
		if err := json.Unmarshal([]byte(r.FormValue("message")), &meta); err != nil || meta.ChatID != "chat" ||
			meta.Text != caption || len(meta.Attachments) != 1 || meta.Attachments[0].ContentType != "image/png" {
			t.Errorf("invalid image metadata: %+v (%v)", meta, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		part, _, err := r.FormFile(meta.Attachments[0].Part)
		if err != nil {
			t.Errorf("missing outgoing image: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer part.Close()
		data, err := io.ReadAll(part)
		if err != nil || !bytes.Equal(data, png) {
			t.Error("outgoing image bytes changed")
		}
		keys <- r.Header.Get("Idempotency-Key")
		if sends.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"message_ids":["image-delivered"]}`)
	})
	a.cfg.showCredits = true
	startWorkers(t, a)
	sendEvent(t, server, event{EventID: "image", ChatID: "chat", UserID: "user", Text: "Нарисуй кота"})
	await(t, "generated image delivered after a retry", func() bool {
		return scalar(t, a, "SELECT count(*) FROM messenger_outbox WHERE status='sent'") == 1
	})
	if sends.Load() != 2 || calls.Load() != 1 {
		t.Fatalf("image was generated %d times and sent %d times", calls.Load(), sends.Load())
	}
	if first, retry := <-keys, <-keys; first == "" || first != retry {
		t.Fatal("image retry changed the idempotency key")
	}
	if got := scalar(t, a, "SELECT sum(delta) FROM credit_entries"); got != 790 {
		t.Fatalf("balance after image = %d, want 790", got)
	}
	sendEvent(t, server, event{EventID: "following-image", ChatID: "chat", UserID: "user", Text: "Дальше"})
	await(t, "text reply after image", func() bool {
		return p.text("chat") == "Продолжаем.\n\n💬 Генерация текста: 0 кредитов\n💜 Осталось: 790"
	})
}

func TestGenerationChargesRoundToTheActualDebit(t *testing.T) {
	a := app{cfg: config{creditsPerUSD: 100000}}
	imageCost, searchCost := int64(15000), int64(11000)
	output := aiOutput{imageCost: &imageCost, webSearchCost: &searchCost}
	const want = "💬 Генерация текста: 2 кредита\n🎨 Генерация картинки: 1 кредит\n🔎 Веб-поиск: 1 кредит\nПодготовка вложений: 1 кредит\n💜 Осталось: 995"
	if got := a.generationCharges(output, 38000, 9000, 995); got != want {
		t.Fatalf("generation charges = %q, want %q", got, want)
	}
}

func TestResetAndParallelChats(t *testing.T) {
	var p testPlatform
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	a, server := testApp(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch {
		case bytes.Contains(raw, []byte("FIRST_SENTENCE")):
			close(started)
			select {
			case <-release:
				aiResponse(w, "first answer", "0")
			case <-r.Context().Done():
			}
		case bytes.Contains(raw, []byte("AFTER_RESET")):
			if bytes.Contains(raw, []byte("FIRST_SENTENCE")) || bytes.Contains(raw, []byte("DROP_ME")) {
				t.Error("reset leaked old text into new context")
			}
			aiResponse(w, "after reset", "0")
		default:
			aiResponse(w, "parallel", "0")
		}
	}, p.serve)
	startWorkers(t, a)
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	sendEvent(t, server, event{EventID: "a", ChatID: "a", UserID: "a", Text: "FIRST_SENTENCE"})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("AI did not start")
	}
	sendEvent(t, server, event{EventID: "drop", ChatID: "a", UserID: "a", Text: "DROP_ME"})
	sendEvent(t, server, event{EventID: "reset", ChatID: "a", UserID: "a", Text: "/reset"})
	sendEvent(t, server, event{EventID: "new", ChatID: "a", UserID: "a", Text: "AFTER_RESET"})
	sendEvent(t, server, event{EventID: "parallel", ChatID: "b", UserID: "b", Text: "OTHER_THREAD"})
	await(t, "other chat", func() bool { return p.text("b") == "parallel" })
	if p.text("a") != "" {
		t.Fatal("reset reply sent while AI request was running")
	}
	releaseOnce.Do(func() { close(release) })
	await(t, "ordered replies", func() bool {
		return p.text("a") == "first answer|Начали новый диалог 💜|after reset"
	})
}

func TestPaidAndTestOrders(t *testing.T) {
	var p testPlatform
	var receipts atomic.Int32
	var creates atomic.Int32
	a, server := testApp(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/payments":
			creates.Add(1)
			key := r.Header.Get("Idempotency-Key")
			fmt.Fprintf(w, `{"payment_id":%q,"payment_url":"https://pay.example/confirm","status":"pending"}`, key)
		case "/v1/receipts":
			receipts.Add(1)
			w.WriteHeader(201)
			fmt.Fprint(w, `{"id":"receipt","url":"https://tax.example/receipt"}`)
		default:
			w.WriteHeader(404)
		}
	}, p.serve)
	startWorkers(t, a)
	sendEvent(t, server, event{EventID: "buy", ChatID: "chat", UserID: "user", Text: "/buy"})
	for _, testing := range []bool{true, false} {
		eventID := fmt.Sprintf("click-%t", testing)
		click := event{Type: "button_pressed", EventID: eventID, ChatID: "chat",
			UserID: "user", InteractionID: eventID, Payload: "buy:1000"}
		sendEvent(t, server, click)
		sendEvent(t, server, click)
		var key string
		await(t, "pending payment", func() bool {
			return a.db.QueryRow("SELECT id FROM orders WHERE status='pending' AND source_event_id=?", eventID).Scan(&key) == nil
		})
		raw := fmt.Sprintf(`{"idempotency_key":%q,"payment":{"id":%q,"status":"succeeded","paid":true,
			"test":%t,"captured_at":"2026-12-07T12:00:00Z","description":"1000 кредитов для Шуры",
			"amount":{"value":"19.00","currency":"RUB"}}}`, key, key, testing)
		for range 2 {
			post(t, server.URL+"/v1/events/payment", "application/json", strings.NewReader(raw), 204)
		}
		if testing {
			if receipts.Load() != 0 || scalar(t, a, "SELECT count(*) FROM orders WHERE receipt_status='skipped'") != 1 {
				t.Fatal("test payment unexpectedly created a receipt")
			}
		}
	}
	await(t, "receipt message", func() bool {
		return strings.Contains(p.text("chat"), "Чек об оплате: https://tax.example/receipt")
	})
	if got := scalar(t, a, `SELECT count(*) FROM messenger_outbox
		WHERE json_extract(CAST(body AS TEXT),'$.link_preview')='disabled'`); got != 1 {
		t.Fatalf("queued %d messages with link previews disabled, want 1", got)
	}
	if creates.Load() != 2 || receipts.Load() != 1 || scalar(t, a, "SELECT sum(delta) FROM credit_entries") != 3000 {
		t.Fatal("payment, receipt or credit was duplicated")
	}
}

func TestPurchaseButtonDoesNotWaitForGeneration(t *testing.T) {
	var p testPlatform
	started, release := make(chan struct{}), make(chan struct{})
	a, server := testApp(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/payments":
			fmt.Fprint(w, `{"payment_id":"payment","payment_url":"https://pay.example/confirm","status":"pending"}`)
		case "/v1/responses":
			close(started)
			select {
			case <-release:
				aiResponse(w, "ответ", "0")
			case <-r.Context().Done():
			}
		default:
			w.WriteHeader(404)
		}
	}, p.serve)
	startWorkers(t, a)
	defer close(release)
	sendEvent(t, server, event{EventID: "message", ChatID: "chat", UserID: "user", Text: "question"})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("AI did not start")
	}
	sendEvent(t, server, event{Type: "button_pressed", EventID: "click", ChatID: "chat",
		UserID: "user", InteractionID: "button", Payload: "buy:1000"})
	await(t, "payment link during generation", func() bool {
		return p.text("chat") == "Оплата 1000 кредитов за 19 ₽"
	})
}

func TestMissingHistoryImage(t *testing.T) {
	var p testPlatform
	var queries atomic.Int32
	a, server := testApp(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/files":
			fmt.Fprint(w, `{"response":{"id":"file-old"}}`)
		case "/v1/responses":
			raw, _ := io.ReadAll(r.Body)
			switch queries.Add(1) {
			case 1:
				if !bytes.Contains(raw, []byte(`"detail":"auto"`)) {
					t.Error("new image missing detail")
				}
				aiResponse(w, "вижу", "0")
			case 2:
				if !bytes.Contains(raw, []byte("file-old")) || !bytes.Contains(raw, []byte(`"detail":"auto"`)) {
					t.Error("stored legacy image missing file ID or detail")
				}
				w.WriteHeader(400)
				fmt.Fprint(w, `{"error":{"code":"image_file_not_found","message":"file-old"}}`)
			default:
				if bytes.Contains(raw, []byte("file-old")) || !bytes.Contains(raw, []byte("вижу")) {
					t.Error("fallback should preserve the answer and drop the missing image")
				}
				aiResponse(w, "помню текст", "0")
			}
		}
	}, p.serve)
	startWorkers(t, a)
	var body bytes.Buffer
	mp := multipart.NewWriter(&body)
	_ = mp.WriteField("event", `{"type":"message_received","gateway_id":"max-main","event_id":"picture",
		"chat_id":"chat","user_id":"user","chat_type":"dialog","message_id":"picture",
		"attachments":[{"part":"file_1","filename":"photo","content_type":"application/octet-stream"}]}`)
	file, _ := mp.CreateFormFile("file_1", "photo")
	_, _ = file.Write(testPNG(t))
	_ = mp.Close()
	post(t, server.URL+"/v1/events/messenger", mp.FormDataContentType(), bytes.NewReader(body.Bytes()), 204)
	await(t, "image response", func() bool { return p.text("chat") == "вижу" })
	if _, err := a.db.Exec(`UPDATE ai_input SET input_json=json_remove(CAST(input_json AS TEXT),'$[0].content[0].detail')
		WHERE role='user'`); err != nil {
		t.Fatal(err)
	}
	sendEvent(t, server, event{EventID: "later", ChatID: "chat", UserID: "user", Text: "помнишь?"})
	await(t, "image-free retry", func() bool { return p.text("chat") == "вижу|помню текст" })
	if queries.Load() != 3 {
		t.Fatalf("got %d generations, want 3", queries.Load())
	}
}

func TestRejectedImageRetriesWithCaption(t *testing.T) {
	var p testPlatform
	var responses atomic.Int32
	a, server := testApp(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/files":
			fmt.Fprint(w, `{"response":{"id":"file-rejected"}}`)
		case "/v1/responses":
			raw, _ := io.ReadAll(r.Body)
			if !bytes.Contains(raw, []byte("KEEP_CAPTION")) {
				t.Error("caption missing from request")
			}
			if responses.Add(1) == 1 {
				if !bytes.Contains(raw, []byte("file-rejected")) {
					t.Error("initial request did not include image")
				}
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":{"param":"input","message":"Invalid input: Expected image type to be a supported format: .jpeg, .jpg, .png, .gif, .webp but got none."}}`)
				return
			}
			if bytes.Contains(raw, []byte("file-rejected")) {
				t.Error("retry still included the rejected image")
			}
			aiResponse(w, "ответ на подпись", "0")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}, p.serve)
	startWorkers(t, a)
	var body bytes.Buffer
	mp := multipart.NewWriter(&body)
	_ = mp.WriteField("event", `{"type":"message_received","gateway_id":"max-main","event_id":"picture",
		"chat_id":"chat","user_id":"user","chat_type":"dialog","message_id":"picture","text":"KEEP_CAPTION",
		"attachments":[{"part":"file_1","filename":"photo.png","content_type":"image/png"}]}`)
	file, _ := mp.CreateFormFile("file_1", "photo.png")
	_, _ = file.Write(testPNG(t))
	_ = mp.Close()
	post(t, server.URL+"/v1/events/messenger", mp.FormDataContentType(), bytes.NewReader(body.Bytes()), 204)
	await(t, "reply without the rejected image", func() bool {
		return p.text("chat") == unsupportedAttachment+"|ответ на подпись"
	})
	if responses.Load() != 2 {
		t.Fatalf("got %d Responses calls, want 2", responses.Load())
	}
	if scalar(t, a, "SELECT count(*) FROM messenger_inbox i,json_each(i.files_json)") != 0 {
		t.Fatal("rejected image bytes stayed in inbox")
	}
}

func TestUnsupportedAttachmentsNotifyOnceAndRemoveBytes(t *testing.T) {
	var p testPlatform
	a, server := testApp(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Errorf("unsupported file reached %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		if !bytes.Contains(raw, []byte("KEEP_CAPTION")) {
			t.Error("caption missing after unsupported attachments")
		}
		aiResponse(w, "ответ на подпись", "0")
	}, p.serve)
	startWorkers(t, a)
	var body bytes.Buffer
	mp := multipart.NewWriter(&body)
	_ = mp.WriteField("event", `{"type":"message_received","gateway_id":"max-main","event_id":"unsupported",
		"chat_id":"chat","user_id":"user","chat_type":"dialog","message_id":"unsupported","text":"KEEP_CAPTION",
		"attachments":[{"part":"file_1","filename":"archive.zip","content_type":"application/zip"},
		{"part":"file_2","filename":"clip.mp4","content_type":"video/mp4"}]}`)
	for _, part := range []string{"file_1", "file_2"} {
		file, _ := mp.CreateFormFile(part, "file")
		_, _ = file.Write([]byte("unsupported bytes"))
	}
	_ = mp.Close()
	for range 2 {
		post(t, server.URL+"/v1/events/messenger", mp.FormDataContentType(), bytes.NewReader(body.Bytes()), 204)
	}
	await(t, "one notice and reply", func() bool {
		return p.text("chat") == unsupportedVideo+"|ответ на подпись"
	})
	if scalar(t, a, "SELECT count(*) FROM messenger_inbox i,json_each(i.files_json)") != 0 {
		t.Fatal("unsupported attachment bytes stayed in inbox")
	}
}

func TestVideoOnlyNotifiesWithoutCredits(t *testing.T) {
	var p testPlatform
	a, server := testApp(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("video-only message reached %s", r.URL.Path)
		w.WriteHeader(http.StatusBadRequest)
	}, p.serve)
	a.cfg.welcomeCredits = 0
	startWorkers(t, a)

	var body bytes.Buffer
	mp := multipart.NewWriter(&body)
	_ = mp.WriteField("event", `{"type":"message_received","gateway_id":"max-main","event_id":"videos",
		"chat_id":"chat","user_id":"user","chat_type":"dialog","message_id":"videos",
		"attachments":[{"part":"file_1","filename":"clip.mp4","content_type":"video/mp4"},
		{"part":"file_2","filename":"clip.webm","content_type":"video/webm"}]}`)
	for _, part := range []string{"file_1", "file_2"} {
		file, _ := mp.CreateFormFile(part, "file")
		_, _ = file.Write([]byte("video bytes"))
	}
	_ = mp.Close()
	post(t, server.URL+"/v1/events/messenger", mp.FormDataContentType(), bytes.NewReader(body.Bytes()), 204)

	await(t, "one video notice", func() bool {
		return p.text("chat") == unsupportedVideo
	})
	if scalar(t, a, "SELECT count(*) FROM messenger_outbox") != 1 ||
		scalar(t, a, "SELECT count(*) FROM ai_input") != 0 ||
		scalar(t, a, "SELECT count(*) FROM messenger_inbox i,json_each(i.files_json)") != 0 {
		t.Fatal("expected one notice, no AI input and no stored video bytes")
	}
}

func TestMissingOversizedAttachmentCanNotifyWithoutInput(t *testing.T) {
	var p testPlatform
	a, server := testApp(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("no usable input, but Shura called %s", r.URL.Path)
		w.WriteHeader(http.StatusBadRequest)
	}, p.serve)
	startWorkers(t, a)
	sendEvent(t, server, event{EventID: "oversized", ChatID: "chat", UserID: "user",
		AttachmentErrors: []string{"too_large"}})
	await(t, "file-size notice", func() bool {
		return p.text("chat") == "Вложение слишком большое. Попробуй отправить файл поменьше."
	})
	if scalar(t, a, "SELECT count(*) FROM ai_input") != 0 {
		t.Fatal("file-size notice should not create AI input")
	}
}

func TestOpenAIErrorIncludesReason(t *testing.T) {
	cause := errors.New("/v1/responses: HTTP 400 request_id=\"req-test\"")
	raw := []byte(`{"error":{"code":"missing_required_parameter","param":"input","message":"Image detail is required.\nSecond line."}}`)
	err := openAIError(raw, cause)
	want := `/v1/responses: HTTP 400 request_id="req-test" error.code="missing_required_parameter" error.param="input" error.message="Image detail is required.\nSecond line."`
	if !errors.Is(err, cause) || err.Error() != want {
		t.Fatalf("got %v, want %s", err, want)
	}
}

func TestRechargeWaitsForNewMessage(t *testing.T) {
	var p testPlatform
	var requests atomic.Int32
	a, server := testApp(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		raw, _ := io.ReadAll(r.Body)
		if !bytes.Contains(raw, []byte("BEFORE_RECHARGE")) || !bytes.Contains(raw, []byte("AFTER_RECHARGE")) {
			t.Error("new request did not include both accumulated messages")
		}
		aiResponse(w, "после пополнения", "0")
	}, p.serve)
	sendEvent(t, server, event{EventID: "start", ChatID: "chat", UserID: "user", Text: "/start"})
	if _, err := a.db.Exec(`INSERT INTO credit_entries(user_id,kind,source_key,delta,created_at)
		SELECT id,'fixture','debit',-1000,? FROM users`, now()); err != nil {
		t.Fatal(err)
	}
	sendEvent(t, server, event{EventID: "before", ChatID: "chat", UserID: "user", Text: "BEFORE_RECHARGE"})
	if _, err := a.db.Exec(`INSERT INTO credit_entries(user_id,kind,source_key,delta,created_at)
		SELECT id,'fixture','recharge',1000,? FROM users`, now()); err != nil {
		t.Fatal(err)
	}
	startWorkers(t, a)
	await(t, "deferred preparation", func() bool {
		return scalar(t, a, "SELECT count(*) FROM ai_input WHERE state='preparing'") == 1
	})
	if requests.Load() != 0 || scalar(t, a, "SELECT armed FROM chats") != 0 {
		t.Fatal("recharge woke a message that arrived before it")
	}
	sendEvent(t, server, event{EventID: "after", ChatID: "chat", UserID: "user", Text: "AFTER_RECHARGE"})
	await(t, "response after recharge", func() bool {
		return strings.Contains(p.text("chat"), "после пополнения")
	})
}

func TestResetStopsRetryAfterFailure(t *testing.T) {
	var p testPlatform
	var requests atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	a, server := testApp(t, func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(started)
			select {
			case <-release:
				w.WriteHeader(504)
			case <-r.Context().Done():
			}
			return
		}
		t.Error("Old request retried after reset")
		w.WriteHeader(500)
	}, p.serve)
	startWorkers(t, a)
	sendEvent(t, server, event{EventID: "ask", ChatID: "chat", UserID: "user", Text: "Before reset"})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("AI did not start")
	}
	sendEvent(t, server, event{EventID: "reset", ChatID: "chat", UserID: "user", Text: "/reset"})
	close(release)
	await(t, "reset after failed response", func() bool { return p.text("chat") == "Начали новый диалог 💜" })
	if requests.Load() != 1 || scalar(t, a, "SELECT armed+retry_at+ai_failures FROM chats") != 0 {
		t.Fatal("reset left old work scheduled")
	}
}

func TestRestartAfterCommittedReply(t *testing.T) {
	var p testPlatform
	var requests atomic.Int32
	a, server := testApp(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		aiResponse(w, "сохранено", "0.000010")
	}, p.serve)
	sendEvent(t, server, event{EventID: "one", ChatID: "chat", UserID: "user", Text: "one"})
	if err := a.runChat(context.Background(), "1"); err != nil {
		t.Fatal(err)
	}
	if scalar(t, a, "SELECT sum(delta) FROM credit_entries") != 999 ||
		scalar(t, a, "SELECT count(*) FROM messenger_outbox WHERE status='pending'") != 1 {
		t.Fatal("answer and charge were not saved before delivery")
	}
	var path string
	var unused any
	if err := a.db.QueryRow("PRAGMA database_list").Scan(&unused, &unused, &path); err != nil {
		t.Fatal(err)
	}
	if err := a.db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reopened.Close() })
	restarted := &app{cfg: a.cfg, db: reopened, client: a.client, packages: a.packages, agent: a.agent,
		aiSlots: make(chan struct{}, 4), wake: make(chan struct{}, 1)}
	startWorkers(t, restarted)
	await(t, "sending committed reply", func() bool { return p.text("chat") == "сохранено" })
	if requests.Load() != 1 || scalar(t, restarted, "SELECT count(*) FROM credit_entries WHERE kind='ai'") != 1 {
		t.Fatal("restart repeated generation or the charge")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type cancelOnClose struct {
	io.Reader
	cancel context.CancelFunc
}

func (b cancelOnClose) Close() error {
	b.cancel()
	return nil
}

func TestShutdownPersistsCompletedOpenAIResponse(t *testing.T) {
	var p testPlatform
	a, server := testApp(t, p.serve, p.serve)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/responses" {
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
		}
		response := httptest.NewRecorder()
		aiResponse(response, "готовый ответ", "0.000010")
		return &http.Response{StatusCode: http.StatusOK, Body: cancelOnClose{response.Body, cancel}}, nil
	})}
	sendEvent(t, server, event{EventID: "one", ChatID: "chat", UserID: "user", Text: "one"})
	if err := a.runChat(ctx, "1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("worker did not stop: %v", err)
	}
	if scalar(t, a, "SELECT count(*) FROM messenger_outbox WHERE status='pending'") != 1 ||
		scalar(t, a, "SELECT sum(delta) FROM credit_entries") != 999 {
		t.Fatal("shutdown discarded an already completed reply or its charge")
	}
}

func TestOutboxKeepsKeyUntilGatewayConfirmsDelivery(t *testing.T) {
	var receivedKeys []string
	var keysMu sync.Mutex
	a, server := testApp(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}, func(w http.ResponseWriter, r *http.Request) {
		keysMu.Lock()
		defer keysMu.Unlock()
		receivedKeys = append(receivedKeys, r.Header.Get("Idempotency-Key"))
		switch len(receivedKeys) {
		case 1:
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"error":{"code":"request_in_progress","delivery":"unknown"}}`)
		case 2:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"message_ids":["max-id"]}`)
		}
	})
	sendEvent(t, server, event{EventID: "start", ChatID: "chat", UserID: "user", Text: "/start"})
	if err := a.runChat(t.Context(), "1"); err != nil {
		t.Fatal(err)
	}
	started := now()
	for attempt := 1; attempt <= 3; attempt++ {
		if err := a.runOutbox(t.Context(), "1"); err != nil {
			t.Fatal(err)
		}
		if attempt == 1 && scalar(t, a, "SELECT retry_at FROM messenger_outbox") < started+messengerSendTimeout.Milliseconds() {
			t.Fatal("retry was scheduled before the MAX gateway has time to finish")
		}
		if attempt < 3 {
			if scalar(t, a, "SELECT count(*) FROM messenger_outbox WHERE status='pending'") != 1 {
				t.Fatal("outbox settled before receiving MAX message IDs")
			}
			if _, err := a.db.Exec("UPDATE messenger_outbox SET retry_at=0"); err != nil {
				t.Fatal(err)
			}
		}
	}
	keysMu.Lock()
	defer keysMu.Unlock()
	if len(receivedKeys) != 3 || receivedKeys[0] == "" || receivedKeys[1] != receivedKeys[0] ||
		receivedKeys[2] != receivedKeys[0] || scalar(t, a, "SELECT count(*) FROM messenger_outbox WHERE status='sent'") != 1 {
		t.Fatalf("unexpected outbox state or keys: %v", receivedKeys)
	}
}

func TestClosedShopStillDispatchesReceipts(t *testing.T) {
	var p testPlatform
	a, server := testApp(t, p.serve, p.serve)
	a.cfg.shop = false
	sendEvent(t, server, event{EventID: "start", ChatID: "chat", UserID: "user", Text: "/start"})
	if _, err := a.db.Exec(`INSERT INTO orders(id,source_event_id,chat_id,user_id,credits,amount_kopecks,status,receipt_status,created_at)
		VALUES('new','click-1',1,1,1000,1900,'new','waiting',?),
		('paid','click-2',1,1,1000,1900,'paid','pending',?)`, now(), now()); err != nil {
		t.Fatal(err)
	}
	var orders []string
	a.dispatch(t.Context(), func(key string, _ func() error) {
		if order, ok := strings.CutPrefix(key, "order:"); ok {
			orders = append(orders, order)
		}
	})
	if len(orders) != 1 || orders[0] != "paid" {
		t.Fatalf("closed shop dispatched wrong orders: %v", orders)
	}
}

func TestFailedGenerationRecordsCostWithoutCharging(t *testing.T) {
	var p testPlatform
	var calls atomic.Int32
	a, server := testApp(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{"response":{"status":"incomplete","output":[]},"cost_usd":0.00001}`)
	}, p.serve)
	sendEvent(t, server, event{EventID: "one", ChatID: "chat", UserID: "user", Text: "one"})
	for range 3 {
		if err := a.runChat(context.Background(), "1"); err != nil {
			t.Fatal(err)
		}
		if _, err := a.db.Exec("UPDATE chats SET retry_at=0"); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.runChat(context.Background(), "1"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 ||
		scalar(t, a, "SELECT sum(delta) FROM credit_entries") != 1000 ||
		scalar(t, a, "SELECT sum(cost_nano) FROM credit_entries WHERE kind='ai_failed'") != 30000 ||
		scalar(t, a, "SELECT count(*) FROM messenger_outbox WHERE json_extract(CAST(body AS TEXT),'$.text')=?", aiUnavailable) != 1 {
		t.Fatal("generation failure exceeded retry limit, charged credits or missed the error message")
	}
}

func TestContextLimitSkipsOldReadyInputsWithoutCharging(t *testing.T) {
	var p testPlatform
	var requests atomic.Int32
	a, server := testApp(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var body struct {
			Input []struct {
				Content string `json:"content"`
			} `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if len(body.Input) != 2 || body.Input[0].Content != "fresh first" || body.Input[1].Content != "fresh last" {
			t.Errorf("want only the newest input in chronological order: %+v", body.Input)
		}
		aiResponse(w, "ответ", "0")
	}, p.serve)
	a.cfg.contextBytes = 100
	sendEvent(t, server, event{EventID: "start", ChatID: "chat", UserID: "user", Text: "/start"})
	insertInput := func(state, message string, cost int64) {
		t.Helper()
		raw, err := json.Marshal([]map[string]string{{"role": "user", "content": message}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.db.Exec(`INSERT INTO ai_input(chat_id,dialog_no,role,state,input_json,cost_nano,created_at)
			VALUES(1,1,'user',?,?,?,?)`, state, raw, cost, now()); err != nil {
			t.Fatal(err)
		}
	}
	runReady := func() {
		t.Helper()
		if _, err := a.db.Exec("UPDATE chats SET armed=1 WHERE id=1"); err != nil {
			t.Fatal(err)
		}
		if err := a.runChat(t.Context(), "1"); err != nil {
			t.Fatal(err)
		}
	}
	insertInput("in_history", "old history", 0)
	insertInput("ready", strings.Repeat("overflow ", 30), 50000)
	insertInput("ready", "fresh first", 10000)
	insertInput("ready", "fresh last", 20000)
	runReady()
	if scalar(t, a, "SELECT count(*) FROM ai_input WHERE state='in_history' AND role='user'") != 3 ||
		scalar(t, a, "SELECT count(*) FROM ai_input WHERE state='skipped'") != 1 ||
		scalar(t, a, "SELECT reply_to_ai_input_id FROM ai_input WHERE role='assistant'") != 4 ||
		scalar(t, a, "SELECT sum(delta) FROM credit_entries") != 997 ||
		scalar(t, a, "SELECT sum(cost_nano) FROM credit_entries WHERE kind='ai_failed'") != 50000 {
		t.Fatal("context overflow changed existing history or charged for excluded input")
	}
	insertInput("ready", strings.Repeat("oversize ", 30), 70000)
	runReady()
	if requests.Load() != 1 ||
		scalar(t, a, "SELECT count(*) FROM ai_input WHERE state='skipped'") != 2 ||
		scalar(t, a, "SELECT sum(delta) FROM credit_entries") != 997 ||
		scalar(t, a, "SELECT sum(cost_nano) FROM credit_entries WHERE kind='ai_failed'") != 120000 {
		t.Fatal("oversize input caused an AI call or charged the user")
	}
}

func TestReceiptRetryDelaysAndLimits(t *testing.T) {
	for _, tc := range []struct {
		name, firstError, laterError string
		attempts                     int
	}{
		{"authorization failures", "npd_auth_failed", "npd_auth_failed", 6},
		{"unknown outcome", "outcome_unknown", "outcome_unknown", 3},
		{"unknown outcome followed by authorization failure", "outcome_unknown", "npd_auth_failed", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p testPlatform
			var calls atomic.Int32
			a, server := testApp(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/receipts" {
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				code := tc.laterError
				if calls.Add(1) == 1 {
					code = tc.firstError
				}
				w.WriteHeader(http.StatusBadGateway)
				fmt.Fprintf(w, `{"error":%q}`, code)
			}, p.serve)
			sendEvent(t, server, event{EventID: "start", ChatID: "chat", UserID: "user", Text: "/start"})
			if _, err := a.db.Exec(`INSERT INTO orders(id,source_event_id,chat_id,user_id,credits,amount_kopecks,status,created_at)
				SELECT 'order','click',id,user_id,1000,1900,'pending',? FROM chats`, now()); err != nil {
				t.Fatal(err)
			}
			raw := `{"idempotency_key":"order","payment":{"id":"payment","status":"succeeded","paid":true,
				"test":false,"captured_at":"2026-12-07T12:00:00Z","amount":{"value":"19.00","currency":"RUB"}}}`
			post(t, server.URL+"/v1/events/payment", "application/json", strings.NewReader(raw), 204)
			delays := []int64{30000, 45000, 60000, 60000, 60000}
			for attempt := 1; attempt <= tc.attempts; attempt++ {
				start := now()
				if err := a.runOrder(t.Context(), "order"); err != nil {
					t.Fatal(err)
				}
				if attempt == tc.attempts {
					break
				}
				delay := delays[attempt-1]
				due := scalar(t, a, "SELECT retry_at FROM orders")
				if due < start+delay || due > now()+delay {
					t.Fatalf("attempt %d: expected retry after %d ms; got %d ms", attempt, delay, due-start)
				}
				if err := a.runOrder(t.Context(), "order"); err != nil || calls.Load() != int32(attempt) {
					t.Fatalf("order retried before retry_at: %v", err)
				}
				if _, err := a.db.Exec("UPDATE orders SET retry_at=0"); err != nil {
					t.Fatal(err)
				}
			}
			if err := a.runOrder(t.Context(), "order"); err != nil {
				t.Fatal(err)
			}
			if calls.Load() != int32(tc.attempts) ||
				scalar(t, a, "SELECT count(*) FROM orders WHERE status='paid' AND receipt_status='failed'") != 1 ||
				scalar(t, a, "SELECT sum(delta) FROM credit_entries") != 2000 {
				t.Fatal("receipt retry limit or completed credit was lost")
			}
		})
	}
}

func TestCleanupScopesDialogNumberToChat(t *testing.T) {
	var p testPlatform
	a, server := testApp(t, p.serve, p.serve)
	sendEvent(t, server, event{EventID: "a", ChatID: "a", UserID: "a", Text: "one"})
	sendEvent(t, server, event{EventID: "b", ChatID: "b", UserID: "b", Text: "two"})
	old := time.Now().Add(-31 * 24 * time.Hour).UnixMilli()
	statements := []struct {
		query string
		args  []any
	}{
		{"UPDATE dialogs SET closed_at=? WHERE chat_id=1", []any{old}},
		{"INSERT INTO dialogs(chat_id,dialog_no,created_at) VALUES(1,2,?)", []any{now()}},
		{"UPDATE chats SET dialog_no=2 WHERE id=1", nil},
		{`INSERT INTO ai_input(chat_id,dialog_no,role,state,created_at) VALUES
			(1,1,'user','in_history',?),(1,2,'user','in_history',?),(2,1,'user','in_history',?)`, []any{old, old, old}},
		{"UPDATE messenger_inbox SET received_at=?", []any{old}},
	}
	for _, statement := range statements {
		if _, err := a.db.Exec(statement.query, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.cleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if scalar(t, a, "SELECT count(*) FROM ai_input") != 2 ||
		scalar(t, a, "SELECT count(*) FROM ai_input WHERE chat_id=2 AND dialog_no=1") != 1 ||
		scalar(t, a, "SELECT count(*) FROM messenger_inbox") != 0 ||
		scalar(t, a, "SELECT count(*) FROM credit_entries") != 2 {
		t.Fatal("cleanup removed live history or did not prune the expired dialog and raw inbox")
	}
}
