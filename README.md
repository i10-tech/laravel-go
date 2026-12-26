# i10 for Laravel for Go

[i10](https://docs.i10.tech) mail transport and Laravel package for [Laravel for Go](https://go.laravel.com). Requires Go 1.27 and `go.laravel.com` v0.5.0 or later.

## Install

```bash
go get github.com/i10-tech/laravel-go
```

Register the package in `bootstrap/app.go`:

```go
package bootstrap

import (
	i10 "github.com/i10-tech/laravel-go"
	laravel "go.laravel.com"
)

func Options() laravel.Options {
	return laravel.Options{
		Packages: []laravel.Package{i10.New()},
	}
}
```

## Setup

Set `MAIL_MAILER` and `I10_API_KEY` in `.env`:

```ini
MAIL_MAILER=i10
I10_API_KEY=i10_live_123456789
```

You can point the transport at another base URL with `I10_BASE_URL` (default `https://api.i10.tech`), or override settings in code via `i10.New(func(cfg *i10.Config) { ... })`.

## Sending a mailable

Define a `mail.Mailable` as usual and send or queue it with `mail.To`:

```go
package mails

import (
	"context"
	"fmt"

	"go.laravel.com/mail"
)

type OrderShipped struct {
	OrderID int
}

func (m OrderShipped) Build(ctx context.Context) mail.Message {
	return mail.Message{
		Subject: fmt.Sprintf("Order #%d has shipped", m.OrderID),
		View:    "mails.order-shipped",
		Data:    m,
	}
}
```

```go
err := mail.To(customer).Queue(r, mails.OrderShipped{OrderID: 42})
```

Attachments added with `mail.AttachURL` are sent as `path`, which the i10 API refuses with HTTP 422; use `mail.AttachData`, `mail.AttachFile`, or `mail.AttachDisk` instead.

## Templates and topics

Use `i10.Template` for hosted templates and `i10.Topic` for subscription topics:

```go
import (
	i10 "github.com/i10-tech/laravel-go"
	"go.laravel.com/mail"
)

welcome := mail.Message{
	Subject: "Welcome to Acme",
	Options: []mail.TransportOption{
		i10.Template{
			ID:        "welcome",
			Variables: map[string]any{"CTA_LINK": "https://acme.test/start"},
		},
	},
}

changelog := mail.Message{
	Subject: "What's new in October",
	View:    "mails.changelog",
	Data:    "October",
	Options: []mail.TransportOption{i10.Topic{ID: "product-updates"}},
}
```

## Coming from the built-in Resend mailer

1. Add `github.com/i10-tech/laravel-go` and list `i10.New()` in `bootstrap/app.go`.
2. Change `MAIL_MAILER=resend` to `MAIL_MAILER=i10` in `.env`.
3. Replace `RESEND_API_KEY` with `I10_API_KEY`.
4. Replace `go.laravel.com/mail/resend` imports with `i10 "github.com/i10-tech/laravel-go"` for `Template`, `Topic`, and custom `Transport` instances.
5. Keep your mailables, views, attachments, inline images, tags, headers, queued mail, failover lists (with `"i10"`), tracing, and test fakes unchanged.

## License

[MIT](LICENSE)
