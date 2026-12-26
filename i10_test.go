package i10_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/google/go-cmp/cmp"
	i10 "github.com/i10-tech/laravel-go"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"
	"go.laravel.com/mail"
	"go.laravel.com/mailtest"
	"go.laravel.com/routing"
	"go.laravel.com/web"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func appContext(t *testing.T) context.Context {
	t.Helper()

	return laraveltest.New(t, laravel.Options{Config: laraveltest.Config()}).Context()
}

func newApp(t testing.TB, with ...laraveltest.Option) *laraveltest.Client {
	t.Helper()

	return laraveltest.New(t, laravel.Options{
		Packages: []laravel.Package{i10.New()},
	}, with...)
}

func render(t *testing.T, message mail.Message) *mail.Email {
	t.Helper()
	mailer, err := mail.New(mail.Options{
		Config:     config.Default(),
		Transports: map[string]mail.Transport{"log": mail.LogTransport{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	email, err := mailer.To(mail.Address{Name: "Taylor", Email: "taylor@laravel.com"}).Render(context.Background(), message)
	if err != nil {
		t.Fatal(err)
	}

	return email
}

type received struct {
	method string
	header http.Header
	path   string
	body   map[string]any
}

func server(t *testing.T, status int, answer string) (*httptest.Server, *received) {
	t.Helper()
	got := &received{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.method, got.header, got.path = r.Method, r.Header.Clone(), r.URL.Path
		data, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(data, &got.body); err != nil {
			t.Error(err)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)

	return srv, got
}

type orderShipped struct {
	OrderID int
}

func (m orderShipped) Build(_ context.Context) mail.Message {
	return mail.Message{
		Subject: "Order shipped",
		HTML:    `<p>Order shipped <img src="cid:logo"></p>`,
		Text:    "Order shipped",
		CC:      []mail.Address{{Email: "sales@acme.test"}},
		BCC:     []mail.Address{{Email: "audit@acme.test"}},
		ReplyTo: []mail.Address{{Name: "Support", Email: "support@acme.test"}},
		Headers: map[string]string{"X-Order": "42"},
		Tags:    map[string]string{"category": "shipping", "env": "prod"},
		Attachments: []mail.Attachment{
			mail.AttachData([]byte("PDF"), "receipt.pdf"),
		},
		Inline: map[string]mail.Attachment{
			"logo": mail.AttachData([]byte("PNG"), "logo.png"),
		},
		Options: []mail.TransportOption{i10.Topic{ID: "order-updates"}},
	}
}

type outbox struct {
	mu     sync.Mutex
	emails []*mail.Email
}

func (o *outbox) Send(_ context.Context, email *mail.Email) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.emails = append(o.emails, email)

	return nil
}

func (o *outbox) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()

	return len(o.emails)
}

func TestSendPostsTheEmailToI10(t *testing.T) {
	srv, got := server(t, http.StatusOK, `{"id":"msg_1"}`)
	email := render(t, mail.Message{
		Subject:     "Welcome",
		Text:        "Hi",
		BCC:         []mail.Address{{Email: "audit@acme.test"}},
		Tags:        map[string]string{"category": "welcome"},
		Headers:     map[string]string{"X-Campaign": "fall"},
		Attachments: []mail.Attachment{mail.AttachData([]byte("PDF"), "a.pdf"), mail.AttachURL("https://acme.test/b.pdf")},
		Options:     []mail.TransportOption{i10.Topic{ID: "product-updates"}},
	})

	if err := (&i10.Transport{Key: "i10_123", Endpoint: srv.URL}).Send(appContext(t), email); err != nil {
		t.Fatal(err)
	}

	if got.method != http.MethodPost || got.path != "/emails" || got.header.Get("Authorization") != "Bearer i10_123" || got.header.Get("Idempotency-Key") != email.ID {
		t.Errorf("method %s, path %s, headers %v", got.method, got.path, got.header)
	}
	if got.header.Get("User-Agent") != "i10-laravel-go/0.1.0" {
		t.Errorf("User-Agent = %q, want i10-laravel-go/0.1.0", got.header.Get("User-Agent"))
	}
	want := map[string]any{
		"from":     `"Laravel" <hello@example.com>`,
		"to":       []any{`"Taylor" <taylor@laravel.com>`},
		"bcc":      []any{"audit@acme.test"},
		"subject":  "Welcome",
		"text":     "Hi",
		"headers":  map[string]any{"X-Campaign": "fall"},
		"tags":     []any{map[string]any{"name": "category", "value": "welcome"}},
		"topic_id": "product-updates",
		"attachments": []any{
			map[string]any{"filename": "a.pdf", "content_type": "application/pdf", "content": "UERG"},
			map[string]any{"filename": "b.pdf", "content_type": "application/pdf", "path": "https://acme.test/b.pdf"},
		},
	}
	if diff := cmp.Diff(want, got.body); diff != "" {
		t.Errorf("payload (-want +got):\n%s", diff)
	}
}

func TestATemplateSuppliesTheBody(t *testing.T) {
	srv, got := server(t, http.StatusOK, `{"id":"msg_1"}`)
	template := i10.Template{ID: "welcome", Variables: map[string]any{"CTA_LINK": "https://acme.test/start"}}

	if err := (&i10.Transport{Key: "i10_123", Endpoint: srv.URL}).Send(appContext(t), render(t, mail.Message{Options: []mail.TransportOption{template}})); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(map[string]any{"id": "welcome", "variables": map[string]any{"CTA_LINK": "https://acme.test/start"}}, got.body["template"]); diff != "" {
		t.Errorf("template (-want +got):\n%s", diff)
	}
	for _, absent := range []string{"html", "text", "subject", "headers", "cc", "bcc", "reply_to", "tags", "attachments", "topic_id"} {
		if _, exists := got.body[absent]; exists {
			t.Errorf("empty field %q was included in payload: %v", absent, got.body[absent])
		}
	}

	err := (&i10.Transport{Key: "i10_123", Endpoint: srv.URL}).Send(appContext(t), render(t, mail.Message{Text: "Hi", Options: []mail.TransportOption{template}}))
	if err == nil || !strings.Contains(err.Error(), "can't set View or Text") {
		t.Errorf("a template with a body sent: %v", err)
	}
}

func TestAnI10RejectionShowsItsMessage(t *testing.T) {
	srv, _ := server(t, http.StatusUnprocessableEntity, `{"statusCode":422,"message":"Invalid to field."}`)

	err := (&i10.Transport{Key: "i10_123", Endpoint: srv.URL}).Send(appContext(t), render(t, mail.Message{Text: "Hi"}))
	if err == nil || !strings.Contains(err.Error(), "HTTP 422: Invalid to field.") {
		t.Errorf("got %v", err)
	}
	if rejected, ok := errors.AsType[*mail.RejectedError](err); !ok || rejected.Provider != "i10" || rejected.Status != 422 || !rejected.Permanent() {
		t.Errorf("got %#v, want a permanent *mail.RejectedError with status 422", err)
	}

	outageSrv, _ := server(t, http.StatusServiceUnavailable, "upstream unavailable")
	outageErr := (&i10.Transport{Key: "i10_123", Endpoint: outageSrv.URL}).Send(appContext(t), render(t, mail.Message{Text: "Hi"}))
	if rejected, ok := errors.AsType[*mail.RejectedError](outageErr); !ok || rejected.Status != 503 || rejected.Permanent() {
		t.Errorf("503 returned %#v, want non-permanent *mail.RejectedError", outageErr)
	}
	if !strings.Contains(outageErr.Error(), "HTTP 503: upstream unavailable") {
		t.Errorf("plain-text refusal = %v", outageErr)
	}

	rateLimitSrv, _ := server(t, http.StatusTooManyRequests, `{"message":"Rate limit exceeded."}`)
	rateErr := (&i10.Transport{Key: "i10_123", Endpoint: rateLimitSrv.URL}).Send(appContext(t), render(t, mail.Message{Text: "Hi"}))
	if rejected, ok := errors.AsType[*mail.RejectedError](rateErr); !ok || rejected.Status != 429 || rejected.Permanent() {
		t.Errorf("429 returned %#v, want non-permanent *mail.RejectedError", rateErr)
	}

	if err := (&i10.Transport{Endpoint: srv.URL}).Send(appContext(t), render(t, mail.Message{Text: "Hi"})); err == nil || !strings.Contains(err.Error(), "set I10_API_KEY") {
		t.Errorf("without a key: %v", err)
	}
}

func TestPackageSendsThroughMailMailerEnvToLocalServer(t *testing.T) {
	srv, got := server(t, http.StatusOK, `{"id":"msg_app_1"}`)
	client := newApp(t, laraveltest.Env(map[string]string{
		"APP_NAME":          "Acme",
		"MAIL_MAILER":       "i10",
		"MAIL_FROM_ADDRESS": "orders@acme.test",
		"I10_API_KEY":       "i10_live_key",
		"I10_BASE_URL":      srv.URL + "/",
	}))

	err := mail.To(mail.Addr("ada@acme.test", "Ada")).Send(client.Context(), orderShipped{OrderID: 42})
	if err != nil {
		t.Fatal(err)
	}

	if got.method != http.MethodPost || got.path != "/emails" {
		t.Errorf("request = %s %s, want POST /emails", got.method, got.path)
	}
	if got.header.Get("Authorization") != "Bearer i10_live_key" {
		t.Errorf("Authorization = %q", got.header.Get("Authorization"))
	}
	if got.header.Get("Idempotency-Key") == "" {
		t.Error("Idempotency-Key header is empty")
	}
	if got.header.Get("User-Agent") != "i10-laravel-go/0.1.0" {
		t.Errorf("User-Agent = %q", got.header.Get("User-Agent"))
	}
	if !strings.HasPrefix(got.header.Get("Content-Type"), "application/json") {
		t.Errorf("Content-Type = %q", got.header.Get("Content-Type"))
	}

	want := map[string]any{
		"from":     `"Acme" <orders@acme.test>`,
		"to":       []any{`"Ada" <ada@acme.test>`},
		"cc":       []any{"sales@acme.test"},
		"bcc":      []any{"audit@acme.test"},
		"reply_to": []any{`"Support" <support@acme.test>`},
		"subject":  "Order shipped",
		"html":     `<p>Order shipped <img src="cid:logo"></p>`,
		"text":     "Order shipped",
		"headers":  map[string]any{"X-Order": "42"},
		"tags": []any{
			map[string]any{"name": "category", "value": "shipping"},
			map[string]any{"name": "env", "value": "prod"},
		},
		"topic_id": "order-updates",
		"attachments": []any{
			map[string]any{"filename": "receipt.pdf", "content_type": "application/pdf", "content": "UERG"},
			map[string]any{"filename": "logo.png", "content_type": "image/png", "content": "UE5H", "content_id": "logo"},
		},
	}
	if diff := cmp.Diff(want, got.body); diff != "" {
		t.Errorf("payload (-want +got):\n%s", diff)
	}
}

func TestPackageConfigureAndMailFake(t *testing.T) {
	srv, got := server(t, http.StatusOK, `{"id":"msg_cfg"}`)
	client := laraveltest.New(t, laravel.Options{
		Packages: []laravel.Package{
			i10.New(func(cfg *i10.Config) {
				cfg.Key = "i10_override"
				cfg.Endpoint = srv.URL
			}),
		},
	}, laraveltest.Env(map[string]string{
		"MAIL_MAILER": "i10",
		"I10_API_KEY": "i10_env_key",
	}))

	if err := mail.To(mail.Addr("ada@acme.test")).Send(client.Context(), mail.Message{Subject: "Hi", Text: "Hello"}); err != nil {
		t.Fatal(err)
	}
	if got.header.Get("Authorization") != "Bearer i10_override" {
		t.Errorf("Authorization = %q, want Bearer i10_override", got.header.Get("Authorization"))
	}

	fake := mailtest.New(client)
	if err := mail.To(mail.Addr("ada@acme.test")).Send(client.Context(), mail.Message{Subject: "Faked", Text: "Hi"}); err != nil {
		t.Fatal(err)
	}
	fake.AssertSent(func(_ mail.Message, email *mail.Email) bool {
		return email.Subject == "Faked" && email.HasTo("ada@acme.test")
	})
}

func TestDefaultEndpointAndHTTPClientFake(t *testing.T) {
	client := newApp(t, laraveltest.Env(map[string]string{
		"MAIL_MAILER": "i10",
		"I10_API_KEY": "i10_fake_key",
	}))
	httpFake := httpclienttest.New(client).
		Respond("api.i10.tech/emails", httpclienttest.JSON(map[string]any{"id": "msg_fake_1"}))

	if err := mail.To(mail.Addr("ada@acme.test")).Send(client.Context(), mail.Message{Subject: "Hello", Text: "World"}); err != nil {
		t.Fatal(err)
	}
	httpFake.AssertSent(func(req *httpclienttest.Request) bool {
		return req.Method == http.MethodPost &&
			req.URL == "https://api.i10.tech/emails" &&
			req.Header.Get("Authorization") == "Bearer i10_fake_key"
	})
}

func TestFailoverFromI10OnOutage(t *testing.T) {
	outageSrv, _ := server(t, http.StatusServiceUnavailable, `{"message":"Service unavailable"}`)
	backup := &outbox{}
	var logs strings.Builder

	client := newApp(t,
		laraveltest.Env(map[string]string{
			"MAIL_MAILER":  "failover",
			"I10_API_KEY":  "i10_key",
			"I10_BASE_URL": outageSrv.URL,
		}),
		laraveltest.OptionFunc(func(_ testing.TB, o *laravel.Options) {
			o.Configure = func(cfg *config.Config, _ *config.Env) {
				cfg.Mail.Failover = []string{"i10", "backup"}
			}
			o.Mailers = map[string]mail.Transport{"backup": backup}
			o.Logger = slog.New(slog.NewTextHandler(&logs, nil))
		}),
	)

	if err := mail.To(mail.Addr("ada@acme.test")).Send(client.Context(), mail.Message{Subject: "Hi", Text: "Fallback"}); err != nil {
		t.Fatal(err)
	}
	if backup.count() != 1 {
		t.Errorf("backup sent %d emails, want 1", backup.count())
	}
	if !strings.Contains(logs.String(), "the i10 mailer failed") {
		t.Errorf("logs lack failover warning:\n%s", logs.String())
	}
}

func TestTracingRecordsProviderMessageID(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	client := laraveltest.New(t, laravel.Options{
		Packages:       []laravel.Package{i10.New()},
		TracerProvider: sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter)),
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Post("/send", func(r *web.Request) *web.Response {
				if err := mail.To(mail.Addr("ada@acme.test")).Send(r, mail.Message{Subject: "Traced", Text: "Hi"}); err != nil {
					return web.Fail(err)
				}
				return web.NoContent()
			})
		}},
	}, laraveltest.Env(map[string]string{
		"MAIL_MAILER": "i10",
		"I10_API_KEY": "i10_trace_key",
	}))
	httpclienttest.New(client).
		Respond("api.i10.tech/emails", httpclienttest.JSON(map[string]any{"id": "msg_trace_123"}))

	client.Post("/send", nil).AssertNoContent()

	var found bool
	for _, span := range exporter.GetSpans() {
		if span.Name != "mail.send" {
			continue
		}
		found = true
		attrs := map[attribute.Key]string{}
		for _, kv := range span.Attributes {
			attrs[kv.Key] = kv.Value.AsString()
		}
		if attrs["mail.mailer"] != "i10" {
			t.Errorf("mail.mailer = %q, want i10", attrs["mail.mailer"])
		}
		if attrs["mail.provider.message_id"] != "msg_trace_123" {
			t.Errorf("mail.provider.message_id = %q, want msg_trace_123", attrs["mail.provider.message_id"])
		}
	}
	if !found {
		t.Fatal("no mail.send span recorded")
	}
}

func TestAttachmentLimitRejectsOversizedAttachments(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	chunk := bytes.Repeat([]byte("a"), 13<<20)
	fsys := fstest.MapFS{
		"part1.bin": {Data: chunk},
		"part2.bin": {Data: chunk},
	}
	email := render(t, mail.Message{
		Subject: "Large",
		Text:    "Two big files",
		Attachments: []mail.Attachment{
			mail.AttachFS(fsys, "part1.bin"),
			mail.AttachFS(fsys, "part2.bin"),
		},
	})

	err := (&i10.Transport{Key: "i10_123", Endpoint: srv.URL}).Send(appContext(t), email)
	if err == nil || !strings.Contains(err.Error(), "i10: the attachment part2.bin takes the email's attachments over 25 MiB") {
		t.Errorf("got %v, want attachment limit error", err)
	}
	if calls != 0 {
		t.Errorf("HTTP server received %d calls, want 0", calls)
	}
}

func TestQueuedEmailRoundTripPreservesOptions(t *testing.T) {
	srv, got := server(t, http.StatusOK, `{"id":"msg_queued"}`)
	email := render(t, mail.Message{
		Subject: "Welcome",
		Options: []mail.TransportOption{
			i10.Template{ID: "welcome", Variables: map[string]any{"NAME": "Taylor"}},
			i10.Topic{ID: "onboarding"},
		},
	})

	raw, err := json.Marshal(email)
	if err != nil {
		t.Fatal(err)
	}
	var decoded mail.Email
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}

	if err := (&i10.Transport{Key: "i10_123", Endpoint: srv.URL}).Send(appContext(t), &decoded); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(map[string]any{"id": "welcome", "variables": map[string]any{"NAME": "Taylor"}}, got.body["template"]); diff != "" {
		t.Errorf("template (-want +got):\n%s", diff)
	}
	if got.body["topic_id"] != "onboarding" {
		t.Errorf("topic_id = %v, want onboarding", got.body["topic_id"])
	}
}
