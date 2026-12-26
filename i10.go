// Package i10 provides a [laravel.Package] and [mail.Transport] that deliver
// email through the i10 HTTP API, along with i10-specific options for hosted
// [Template] rendering and [Topic] subscriptions.
//
// Install the package in bootstrap/app.go to register the "i10" mailer:
//
//	laravel.Options{
//		Packages: []laravel.Package{i10.New()},
//	}
//
// Pass [Template] or [Topic] in [mail.Message.Options] when sending through
// [Transport]:
//
//	mail.Message{
//		Subject: "Welcome to Acme",
//		Options: []mail.TransportOption{i10.Template{ID: "welcome", Variables: map[string]any{"CTA_LINK": link}}},
//	}
package i10

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/httpclient"
	"go.laravel.com/mail"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	version         = "0.1.0"
	defaultEndpoint = "https://api.i10.tech"
	userAgent       = "i10-laravel-go/" + version
)

// Config holds the settings for the i10 Laravel package.
type Config struct {
	// Key is the i10 API key, read from I10_API_KEY.
	Key string
	// Endpoint overrides the i10 API base URL, read from I10_BASE_URL. Empty
	// defaults to "https://api.i10.tech".
	Endpoint string
}

// Package registers the "i10" mailer with a Laravel application. Install it
// with laravel.Options.Packages.
type Package struct {
	configure []func(cfg *Config)
}

// New returns the i10 Laravel package. Each configure function changes the
// settings that the package reads from the application's environment.
func New(configure ...func(cfg *Config)) *Package {
	return &Package{configure: configure}
}

// Register installs the "i10" mailer on app using I10_API_KEY and
// I10_BASE_URL from app.Env().
func (p *Package) Register(app *laravel.Registrar) error {
	env := app.Env()
	cfg := Config{
		Key:      env.String("I10_API_KEY", ""),
		Endpoint: env.String("I10_BASE_URL", ""),
	}
	for _, change := range p.configure {
		change(&cfg)
	}

	app.Mailer("i10", &Transport{
		Key:      cfg.Key,
		Endpoint: cfg.Endpoint,
	})

	return nil
}

// Template renders an email using an i10-hosted template instead of a local
// View or Text body. Setting Template alongside View, HTML, or Text returns an
// error during send.
type Template struct {
	// ID is the template identifier in i10.
	ID string `json:"id"`
	// Variables supplies placeholder values for the hosted template.
	Variables map[string]any `json:"variables,omitempty"`
}

// TransportOption returns "i10.template" so [Template] implements
// [mail.TransportOption].
func (Template) TransportOption() string { return "i10.template" }

// Topic associates an email with an i10 subscription topic so recipients can
// unsubscribe from specific categories such as product updates.
type Topic struct {
	// ID is the topic identifier in i10.
	ID string `json:"id"`
}

// TransportOption returns "i10.topic" so [Topic] implements
// [mail.TransportOption].
func (Topic) TransportOption() string { return "i10.topic" }

// Transport implements [mail.Transport] using the i10 POST /emails API.
type Transport struct {
	// Key is the i10 API key (I10_API_KEY).
	Key string
	// Endpoint overrides the i10 API base URL (I10_BASE_URL). Empty defaults to
	// "https://api.i10.tech".
	Endpoint string
}

// Send delivers email through i10 using email.ID as the Idempotency-Key
// header. It sends with the application's HTTP client from ctx, so the
// request appears in traces and httpclienttest fakes answer it. It returns an
// error if Key is empty, if attachments exceed [mail.AttachmentLimit], or if
// the HTTP request fails, and returns a [*mail.RejectedError] on non-2xx
// responses. Send panics if ctx does not carry an application scope.
func (t *Transport) Send(ctx context.Context, email *mail.Email) error {
	if t.Key == "" {
		return errors.New("i10: the mailer has no API key: set I10_API_KEY")
	}
	payload, err := body(ctx, email)
	if err != nil {
		return err
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	endpoint := strings.TrimRight(cmp.Or(t.Endpoint, defaultEndpoint), "/")
	res, err := httpclient.Token(t.Key).
		Header("Idempotency-Key", email.ID).
		UserAgent(userAgent).
		Timeout(30*time.Second).
		Body(data, "application/json").
		Post(ctx, endpoint+"/emails")
	if err != nil {
		return fmt.Errorf("i10: couldn't send the email: %w", err)
	}
	if !res.Successful() {
		return &mail.RejectedError{
			Provider: "i10",
			Status:   res.Status,
			Err:      fmt.Errorf("i10: i10 rejected the email with HTTP %d: %s", res.Status, refusalMessage(res)),
		}
	}

	var created struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(res.Body, &created) == nil && created.ID != "" {
		if span := trace.SpanFromContext(ctx); span.IsRecording() {
			span.SetAttributes(attribute.String("mail.provider.message_id", created.ID))
		}
	}

	return nil
}

type tag struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type attachment struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Content     string `json:"content,omitempty"`
	Path        string `json:"path,omitempty"`
	ContentID   string `json:"content_id,omitempty"`
}

type payload struct {
	From        string            `json:"from"`
	To          []string          `json:"to"`
	CC          []string          `json:"cc,omitempty"`
	BCC         []string          `json:"bcc,omitempty"`
	ReplyTo     []string          `json:"reply_to,omitempty"`
	Subject     string            `json:"subject,omitempty"`
	HTML        string            `json:"html,omitempty"`
	Text        string            `json:"text,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Tags        []tag             `json:"tags,omitempty"`
	Attachments []attachment      `json:"attachments,omitempty"`
	Template    *Template         `json:"template,omitempty"`
	TopicID     string            `json:"topic_id,omitempty"`
}

func body(ctx context.Context, email *mail.Email) (*payload, error) {
	p := &payload{
		From:    email.From.String(),
		To:      addresses(email.To),
		CC:      addresses(email.CC),
		BCC:     addresses(email.BCC),
		ReplyTo: addresses(email.ReplyTo),
		Subject: email.Subject,
		HTML:    email.HTML,
		Text:    email.Text,
		Headers: email.Headers,
	}
	for _, name := range slices.Sorted(maps.Keys(email.Tags)) {
		p.Tags = append(p.Tags, tag{Name: name, Value: email.Tags[name]})
	}

	remaining := int64(mail.AttachmentLimit)
	for _, file := range email.Attachments {
		entry := attachment{
			Filename:    file.Name(),
			ContentType: file.ContentType(),
			ContentID:   file.ContentID(),
			Path:        file.URL(),
		}
		if entry.Path == "" {
			data, err := file.Read(ctx)
			if err != nil {
				return nil, err
			}
			if remaining -= int64(len(data)); remaining < 0 {
				return nil, fmt.Errorf("i10: the attachment %s takes the email's attachments over %d MiB", file.Name(), mail.AttachmentLimit>>20)
			}
			entry.Content = base64.StdEncoding.EncodeToString(data)
		}
		p.Attachments = append(p.Attachments, entry)
	}

	template, ok, err := email.Option[Template]()
	if err != nil {
		return nil, err
	}
	if ok {
		if email.HTML != "" || email.Text != "" {
			return nil, errors.New("i10: an i10 template supplies the email's body, so the message can't set View or Text")
		}
		p.Template = &template
	}
	topic, _, err := email.Option[Topic]()
	if err != nil {
		return nil, err
	}
	p.TopicID = topic.ID

	return p, nil
}

func addresses(list []mail.Address) []string {
	formatted := make([]string, len(list))
	for i, address := range list {
		formatted[i] = address.String()
	}

	return formatted
}

func refusalMessage(res *httpclient.Response) string {
	var refusal struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(res.Body, &refusal) == nil && refusal.Message != "" {
		return refusal.Message
	}

	return strings.TrimSpace(res.Text())
}
