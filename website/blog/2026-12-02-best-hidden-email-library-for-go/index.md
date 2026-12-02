---
slug: best-hidden-email-library-for-go
title: "The Best Email Library for Go You've Never Heard Of"
authors: [kartik]
tags: [go, email, smtp, opensource, backend]
description: Retries, pooling, DKIM, rate limiting, async queues, middleware, and SendGrid/SES adapters behind one interface. A tour of the goemail features most Go developers end up writing by hand.
---

# The Best Email Library for Go You've Never Heard Of

Ask "how do I send email in Go?" and you'll get one of three answers:
`net/smtp`, gomail (now archived), or "just use the SendGrid SDK." Almost
nobody mentions [goemail](https://github.com/KARTIKrocks/goemail). That's
fair: it's young, it's at `v0.4`, and it doesn't have years of Stack Overflow
answers pointing at it yet.

This post is about why it deserves more attention than it gets. It isn't
a feature checklist. It's a walk through the parts of production email that
Go developers keep rebuilding by hand, and what each one looks like when
somebody has already built it.

{/* truncate */}

## 1. One interface, no matter how the mail leaves

Everything in goemail is built around one small interface:

```go
type Sender interface {
    Send(ctx context.Context, email *Email) error
    Close() error
}
```

SMTP implements it. So do the SendGrid, Mailgun, and AWS SES adapters, and
so does the test mock. Your application code talks to a `Mailer`, and the
`Mailer` doesn't care which `Sender` it was given:

```go
var sender email.Sender
var err error

if useSendGrid {
    // SendGrid's HTTP API
    sender, err = sendgrid.New(sendgrid.Config{
        APIKey: os.Getenv("SENDGRID_API_KEY"),
    })
} else {
    // Plain SMTP
    sender, err = email.NewSMTPSender(email.SMTPConfig{
        Host: "smtp.example.com", Port: 587,
        Username: user, Password: pass,
        From: "no-reply@example.com", UseTLS: true,
    })
}
if err != nil {
    log.Fatal(err)
}

// Everything below this line is identical either way.
mailer := email.NewMailer(sender, "no-reply@example.com")
```

Switching providers changes one constructor call. Your call sites, your
templates, and your tests stay the same. If you've ever had a provider
SDK spread through a codebase, you know that's a big deal.

The part that's easy to miss is that the adapters live in **separate Go
modules** under `providers/`. If you only send over SMTP, you never pull in
`aws-sdk-go-v2` or the OpenTelemetry SDK. The core module depends on
`golang.org/x/time` and one small worker-pool package, nothing else.

## 2. Retries that know a bounce from a blip

Every hand-written retry loop starts out as "retry a few times with
backoff." goemail does that too (`MaxRetries` defaults to 3, so up to four
attempts in total, and `RetryDelay` starts at one second and doubles each
time). What it adds is the part people
usually skip: telling a transient SMTP failure (`4yz`, try again later)
apart from a permanent one (`5yz`, this will never succeed).

Retrying a `550 mailbox unavailable` won't deliver anything. It just wastes
time and adds load on a server that has already said no. goemail stops
early on permanent failures. The full story, including why even a correct
retry loop can't promise exactly-once delivery over SMTP, is in
[an earlier post](/blog/smtp-retry-duplicate-emails-in-go).

## 3. Connection pooling and rate limiting are config fields

Opening a fresh TCP + TLS + AUTH connection for every message is the
quickest way to make a bulk send slow. In goemail, pooling is a single
field:

```go
email.SMTPConfig{
    // ...
    PoolSize:  5,   // reuse up to 5 SMTP connections
    RateLimit: 20,  // at most 20 emails per second
}
```

The pool handles idle eviction and connection lifetimes. If a pooled
connection fails partway through a send, it's thrown away instead of going
back into the pool, so one broken connection can't break the next send.
Rate limiting uses `golang.org/x/time/rate`, so you stay under your relay's
per-second limit without writing your own token bucket.

## 4. Fire-and-forget sending that doesn't drop mail on shutdown

Sending email inside an HTTP handler means your users wait on an SMTP
round-trip. The usual fix is `go mailer.Send(...)`. That works until you
deploy, the process exits, and any email still in flight is quietly lost.

`AsyncSender` is the version that handles this properly:

```go
async := email.NewAsyncSender(sender,
    email.WithWorkers(4),
    email.WithQueueSize(1000),
    email.WithErrorHandler(func(ctx context.Context, e *email.Email, err error) {
        log.Printf("background send to %v failed: %v", e.To, err)
    }),
)
// Drains the queue, then closes the wrapped sender too.
defer async.Close()

switch err := async.Send(ctx, msg); {
case errors.Is(err, email.ErrQueueFull):
    // backpressure you can actually see, instead of an unbounded goroutine pile
case err != nil:
    // validation failure, or ErrQueueClosed after shutdown
    log.Printf("could not queue email: %v", err)
}
```

The queue is bounded, so a burst of traffic gives you `ErrQueueFull`
instead of thousands of stuck goroutines. `Close` drains whatever is left
and then closes the wrapped `Sender`, so don't share that sender with
another `Mailer` that outlives the `AsyncSender`.
When you do need to wait for the result, `SendWait` blocks until the send
finishes. And because `AsyncSender` is itself a `Sender`, everything else
in this post still works with it.

## 5. Middleware, the way `net/http` taught you

Logging, metrics, panic recovery, and tracing aren't really email problems.
They show up around every outbound call. goemail handles them the same way
Go HTTP servers do, with middleware:

```go
wrapped := email.Chain(sender,
    email.WithRecovery(),     // outermost: catches panics from everything below
    email.WithSanitization(), // scrub HTMLBody before anything else sees it
    email.WithLogging(email.NewSlogLogger(slog.Default())),
    email.WithMetrics(promCollector), // your MetricsCollector
    otelmail.WithTracing(),           // a span per Send
)

mailer := email.NewMailer(wrapped, "no-reply@example.com")
```

A middleware is just `func(Sender) Sender`, so writing your own (a
recipient denylist, per-tenant throttling, routing staging mail to a test
inbox) takes about ten lines. `WithHooks` gives you `OnSend`, `OnSuccess`,
and `OnFailure` callbacks if you'd rather not write a full middleware.

`WithSanitization` is worth calling out. It runs every HTML body through an
email-focused sanitizer that removes scripts, event handlers, and
`javascript:` URLs before anything is sent. It's opt-in, but it's a good
safety net if user-supplied content ever makes it into a template.

## 6. DKIM signing without another dependency

If your mail doesn't pass DKIM, inbox providers are more and more likely to
put it in spam. Most Go setups either skip DKIM and let the relay handle
it, or pull in a separate signing library and run messages through it
by hand. goemail signs as part of the send:

```go
key, err := email.ParseDKIMPrivateKey(pemBytes) // RSA or Ed25519
if err != nil {
    log.Fatal(err)
}

cfg := email.SMTPConfig{
    // ...
    DKIM: &email.DKIMConfig{
        Domain:     "example.com",
        Selector:   "mail2026",
        PrivateKey: key,
    },
}
```

It supports both RSA-SHA256 and Ed25519-SHA256 (RFC 6376 and RFC 8463),
with relaxed canonicalization by default. If you want to know the
RFC details that quietly break signatures,
[that post](/blog/dkim-signing-in-go-rfc-details) goes through them.

## 7. Tests that check the email, not just that nothing errored

Lots of email code is tested by checking that the error was `nil`. goemail
ships a `MockSender` that records every message, so a test can check what
was actually sent:

```go
mock := email.NewMockSender()
svc := NewSignupService(email.NewMailer(mock, "no-reply@example.com"))

if err := svc.Register(ctx, "ada@example.com"); err != nil {
    t.Fatalf("Register: %v", err)
}

sent := mock.GetEmailsTo("ada@example.com")
if len(sent) != 1 {
    t.Fatalf("expected one verification email, got %d", len(sent))
}
if !strings.Contains(sent[0].HTMLBody, "Verify") {
    t.Errorf("verification email is missing the Verify link")
}
```

`SetSendFunc` lets you inject failures, so you can test what your code
does when the mail server is down, not just when everything works.

## The small things that add up

Some smaller features that don't need a whole section:

- **Header injection protection.** `Validate()` checks header values for
  CRLF injection on every send path, not only the convenient ones
  ([details](/blog/header-injection-vulnerability-in-go-email-code)).
- **Safe concurrent use.** `Mailer` deep-copies every outgoing message, so
  reusing an `*Email` across sends doesn't create shared state
  ([details](/blog/concurrent-go-mailer-deep-copy-email)).
- **Templates** with `html/template` escaping, registered by name on the
  `Mailer` and sent with `SendTemplate`.
- **Batch sending** with a concurrency limit, through `SendBatch`.
- **A webhook receiver** that turns delivery events (bounced, complained,
  opened, clicked...) into one `WebhookEvent` type. Ready-made parsers for
  each provider aren't released yet, so for now you implement the small
  `WebhookParser` interface for your provider yourself.

## Why is it "hidden"?

To be honest, it's new. goemail doesn't have gomail's decade of blog posts
or the SendGrid SDK's marketing budget behind it. It's still before `v1.0`,
so the API can change between minor versions (the
[CHANGELOG](https://github.com/KARTIKrocks/goemail/blob/main/CHANGELOG.md)
lists every change). And if all you need is to send one plain-text email
from a cron job, `net/smtp` and fifteen lines of code is the lighter choice.

But if you run a Go service that owns its outbound email, and you've written
(or are about to write) retries, pooling, a background queue, DKIM, and a
provider abstraction yourself, it's worth an afternoon to see how much of
that you can delete.

```bash
go get github.com/KARTIKrocks/goemail
```

Start with the
[quick start](https://kartikrocks.github.io/goemail/docs/getting-started),
browse the runnable programs in
[`examples/`](https://github.com/KARTIKrocks/goemail/tree/main/examples),
and if it saves you some work, a ⭐ on
[GitHub](https://github.com/KARTIKrocks/goemail) is how a hidden library
becomes a little less hidden.
