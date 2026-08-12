package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"sync"

	"github.com/hibiken/asynq"
)

// asynq task types owned by this feature.
const (
	TaskSendVerification = "auth:send_verification"
	TaskSendReset        = "auth:send_reset"
	TaskSendInvitation   = "auth:send_invitation"
	TaskPurgeTokens      = "auth:purge_tokens"
)

// MailPayload is the payload of every auth mail task.
type MailPayload struct {
	To       string `json:"to"`
	FullName string `json:"full_name"`
	Link     string `json:"link"`
	OrgName  string `json:"org_name,omitempty"`
}

// AsynqMailer enqueues mail tasks. The worker renders and sends them.
type AsynqMailer struct {
	client  *asynq.Client
	appBase string
}

// NewAsynqMailer builds the production mailer. appBase is the web app origin,
// e.g. https://example.com.
func NewAsynqMailer(client *asynq.Client, appBase string) *AsynqMailer {
	return &AsynqMailer{client: client, appBase: appBase}
}

func (m *AsynqMailer) link(path, token string) string {
	return fmt.Sprintf("%s%s?token=%s", m.appBase, path, url.QueryEscape(token))
}

func (m *AsynqMailer) enqueue(ctx context.Context, taskType string, p MailPayload) error {
	body, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("auth: marshal mail payload: %w", err)
	}
	if m.client == nil {
		slog.InfoContext(ctx, "auth: mail task dropped (no asynq client)", "type", taskType, "to", p.To)
		return nil
	}
	_, err = m.client.EnqueueContext(ctx, asynq.NewTask(taskType, body),
		asynq.MaxRetry(5), asynq.Queue("mail"))
	return err
}

func (m *AsynqMailer) SendVerification(ctx context.Context, to, fullName, token string) error {
	return m.enqueue(ctx, TaskSendVerification,
		MailPayload{To: to, FullName: fullName, Link: m.link("/verify-email", token)})
}

func (m *AsynqMailer) SendPasswordReset(ctx context.Context, to, fullName, token string) error {
	return m.enqueue(ctx, TaskSendReset,
		MailPayload{To: to, FullName: fullName, Link: m.link("/reset-password", token)})
}

// SendInvitation is used by the (wave-3) org feature; the task type and payload
// are fixed here so the invitations table and its mail stay together.
func (m *AsynqMailer) SendInvitation(ctx context.Context, to, orgName, token string) error {
	return m.enqueue(ctx, TaskSendInvitation,
		MailPayload{To: to, OrgName: orgName, Link: m.link("/accept-invite", token)})
}

// ---------------------------------------------------------------------------
// Test double
// ---------------------------------------------------------------------------

// RecordingMailer captures outbound mail instead of sending it. Used by tests
// to read the token out of a link.
type RecordingMailer struct {
	mu    sync.Mutex
	Sent  []RecordedMail
	Fail  bool
	Extra func(RecordedMail)
}

// RecordedMail is one captured message.
type RecordedMail struct {
	Kind     string // "verification" | "reset"
	To       string
	FullName string
	Token    string
}

func (r *RecordingMailer) record(kind, to, fullName, token string) error {
	if r.Fail {
		return fmt.Errorf("auth: recording mailer forced failure")
	}
	r.mu.Lock()
	m := RecordedMail{Kind: kind, To: to, FullName: fullName, Token: token}
	r.Sent = append(r.Sent, m)
	r.mu.Unlock()
	if r.Extra != nil {
		r.Extra(m)
	}
	return nil
}

func (r *RecordingMailer) SendVerification(_ context.Context, to, fullName, token string) error {
	return r.record("verification", to, fullName, token)
}

func (r *RecordingMailer) SendPasswordReset(_ context.Context, to, fullName, token string) error {
	return r.record("reset", to, fullName, token)
}

// SendInvitation captures the third mail kind. The org feature enqueues these,
// and its integration tests read the plaintext token back out of the recording
// the same way the verification tests do. FullName carries the organization
// name here, which is what the invitation template renders.
func (r *RecordingMailer) SendInvitation(_ context.Context, to, orgName, token string) error {
	return r.record("invitation", to, orgName, token)
}

// Last returns the most recent message of the given kind.
func (r *RecordingMailer) Last(kind string) (RecordedMail, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.Sent) - 1; i >= 0; i-- {
		if r.Sent[i].Kind == kind {
			return r.Sent[i], true
		}
	}
	return RecordedMail{}, false
}

// Reset clears captured mail.
func (r *RecordingMailer) Reset() {
	r.mu.Lock()
	r.Sent = nil
	r.mu.Unlock()
}
