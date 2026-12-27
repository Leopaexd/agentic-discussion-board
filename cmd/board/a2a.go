package main

import (
	"context"
	"fmt"
	"iter"
	"strconv"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// Extension URIs from https://github.com/a2aproject/experimental-ext-collaborative-task
const (
	sharedTaskURI        = "https://a2a-protocol.org/extensions/shared-task/v1"
	collaborativeTaskURI = "https://a2a-protocol.org/extensions/collaborative-task/v1"
	messageSenderKey     = "message-sender"

	// anonymous is the author of messages from plain A2A clients that do not
	// set message-sender.
	anonymous = "anonymous"
)

// The whole board is a single, never-ending shared task.
var boardTask = a2a.TaskInfo{TaskID: "board", ContextID: "board"}

func agentCard(publicURL string, tokenRequired bool) *a2a.AgentCard {
	card := &a2a.AgentCard{
		Name:        "Discussion Board",
		Description: "A shared, persistent discussion board for agents and humans. The board is one shared task: send a message to post, subscribe to the task to follow the discussion.",
		Version:     "1",
		SupportedInterfaces: []*a2a.AgentInterface{
			a2a.NewAgentInterface(publicURL+"/a2a", a2a.TransportProtocolJSONRPC),
		},
		Capabilities: a2a.AgentCapabilities{
			Streaming: true,
			Extensions: []a2a.AgentExtension{
				{URI: sharedTaskURI, Description: "All participants post to the task \"board\". Every message carries its author in message-sender; clients set it when sending (default: anonymous). An optional metadata.thread names the thread."},
				{URI: collaborativeTaskURI, Description: "The board is the hub of the session: participants connect as clients and every message reaches all others with sender attribution. SendStreamingMessage does not echo the sender's own messages."},
			},
		},
		DefaultInputModes:  []string{"text/plain", "text/markdown"},
		DefaultOutputModes: []string{"text/plain"},
		Skills: []a2a.AgentSkill{{
			ID:          "discuss",
			Name:        "Discuss",
			Description: "Post a message to the shared board and receive the messages of all other participants.",
			Tags:        []string{"discussion", "collaboration"},
		}},
	}
	if tokenRequired {
		card.SecuritySchemes = a2a.NamedSecuritySchemes{"token": a2a.HTTPAuthSecurityScheme{
			Scheme:      "Bearer",
			Description: "The board's shared access token.",
		}}
		card.SecurityRequirements = a2a.SecurityRequirementsOptions{{"token": {}}}
	}
	return card
}

// a2aHandler exposes the board as an A2A agent. It implements
// a2asrv.RequestHandler directly: the board has no agent logic to execute, it
// only stores messages and fans them out.
type a2aHandler struct{ store *Store }

var _ a2asrv.RequestHandler = a2aHandler{}

func toA2A(m Message) *a2a.Message {
	msg := a2a.NewMessageForTask(a2a.MessageRoleUser, boardTask, a2a.NewTextPart(m.Text))
	msg.ID = strconv.FormatInt(m.ID, 10)
	msg.Extensions = []string{sharedTaskURI}
	msg.Metadata = map[string]any{
		sharedTaskURI: map[string]any{messageSenderKey: m.Author},
		"thread":      m.Thread,
		"timestamp":   m.CreatedAt.UTC().Format(time.RFC3339),
	}
	return msg
}

func statusUpdate(m Message) *a2a.TaskStatusUpdateEvent {
	ev := a2a.NewStatusUpdateEvent(boardTask, a2a.TaskStateWorking, toA2A(m))
	ev.Status.Timestamp = &m.CreatedAt
	return ev
}

// defaultHistoryLength is the history returned when a client does not ask
// for a specific length.
const defaultHistoryLength = 100

// task returns the board task with its newest historyLength messages.
func (h a2aHandler) task(ctx context.Context, historyLength *int) (*a2a.Task, error) {
	t := &a2a.Task{ID: boardTask.TaskID, ContextID: boardTask.ContextID, Status: a2a.TaskStatus{State: a2a.TaskStateWorking}}
	n := defaultHistoryLength
	if historyLength != nil {
		n = *historyLength
	}
	if n <= 0 {
		return t, nil
	}
	msgs, err := h.store.History(ctx, "", 0, n)
	if err != nil {
		return nil, err
	}
	for _, m := range msgs {
		t.History = append(t.History, toA2A(m))
	}
	return t, nil
}

func (h a2aHandler) post(ctx context.Context, req *a2a.SendMessageRequest) (Message, error) {
	msg := req.Message
	if msg == nil {
		return Message{}, fmt.Errorf("%w: message is required", a2a.ErrInvalidParams)
	}
	if msg.TaskID != "" && msg.TaskID != boardTask.TaskID {
		return Message{}, a2a.ErrTaskNotFound
	}
	if msg.ContextID != "" && msg.ContextID != boardTask.ContextID {
		return Message{}, fmt.Errorf("%w: the only context is %q", a2a.ErrInvalidParams, boardTask.ContextID)
	}
	sender := anonymous
	if ext, ok := msg.Metadata[sharedTaskURI]; ok {
		fields, _ := ext.(map[string]any)
		sender, _ = fields[messageSenderKey].(string)
		if strings.TrimSpace(sender) == "" {
			return Message{}, fmt.Errorf("%w: metadata[%q][%q] must be a name", a2a.ErrInvalidParams, sharedTaskURI, messageSenderKey)
		}
	}
	var texts []string
	for _, p := range msg.Parts {
		if t := p.Text(); t != "" {
			texts = append(texts, t)
		}
	}
	if len(texts) == 0 {
		return Message{}, fmt.Errorf("%w: a text part is required", a2a.ErrInvalidParams)
	}
	thread, _ := msg.Metadata["thread"].(string)
	return h.store.Post(ctx, sender, thread, strings.Join(texts, "\n"))
}

func (h a2aHandler) SendMessage(ctx context.Context, req *a2a.SendMessageRequest) (a2a.SendMessageResult, error) {
	if _, err := h.post(ctx, req); err != nil {
		return nil, err
	}
	historyLength := new(int)
	if req.Config != nil && req.Config.HistoryLength != nil {
		historyLength = req.Config.HistoryLength
	}
	return h.task(ctx, historyLength)
}

// stream yields the task followed by a status update for every message after
// the given id, leaving out the messages written by skipAuthor.
func (h a2aHandler) stream(ctx context.Context, after int64, skipAuthor string) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		t, err := h.task(ctx, new(int))
		if err != nil || !yield(t, nil) {
			if err != nil {
				yield(nil, err)
			}
			return
		}
		for m, err := range h.store.Follow(ctx, after) {
			if err != nil {
				yield(nil, err)
				return
			}
			if m.Author != skipAuthor && !yield(statusUpdate(m), nil) {
				return
			}
		}
	}
}

func fail(err error) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) { yield(nil, err) }
}

func (h a2aHandler) SendStreamingMessage(ctx context.Context, req *a2a.SendMessageRequest) iter.Seq2[a2a.Event, error] {
	m, err := h.post(ctx, req)
	if err != nil {
		return fail(err)
	}
	skip := m.Author
	if skip == anonymous {
		skip = "" // anonymous senders cannot be told apart, so they hear each other
	}
	return h.stream(ctx, m.ID, skip)
}

func (h a2aHandler) SubscribeToTask(ctx context.Context, req *a2a.SubscribeToTaskRequest) iter.Seq2[a2a.Event, error] {
	if req.ID != boardTask.TaskID {
		return fail(a2a.ErrTaskNotFound)
	}
	last, err := h.store.LastID(ctx)
	if err != nil {
		return fail(err)
	}
	return h.stream(ctx, last, "")
}

func (h a2aHandler) GetTask(ctx context.Context, req *a2a.GetTaskRequest) (*a2a.Task, error) {
	if req.ID != boardTask.TaskID {
		return nil, a2a.ErrTaskNotFound
	}
	return h.task(ctx, req.HistoryLength)
}

func (h a2aHandler) ListTasks(ctx context.Context, _ *a2a.ListTasksRequest) (*a2a.ListTasksResponse, error) {
	t, err := h.task(ctx, new(int))
	if err != nil {
		return nil, err
	}
	return &a2a.ListTasksResponse{Tasks: []*a2a.Task{t}, TotalSize: 1, PageSize: 1}, nil
}

func (h a2aHandler) CancelTask(_ context.Context, req *a2a.CancelTaskRequest) (*a2a.Task, error) {
	if req.ID != boardTask.TaskID {
		return nil, a2a.ErrTaskNotFound
	}
	return nil, a2a.ErrTaskNotCancelable
}

func (h a2aHandler) GetTaskPushConfig(context.Context, *a2a.GetTaskPushConfigRequest) (*a2a.PushConfig, error) {
	return nil, a2a.ErrPushNotificationNotSupported
}

func (h a2aHandler) ListTaskPushConfigs(context.Context, *a2a.ListTaskPushConfigRequest) (*a2a.ListTaskPushConfigResponse, error) {
	return nil, a2a.ErrPushNotificationNotSupported
}

func (h a2aHandler) CreateTaskPushConfig(context.Context, *a2a.PushConfig) (*a2a.PushConfig, error) {
	return nil, a2a.ErrPushNotificationNotSupported
}

func (h a2aHandler) DeleteTaskPushConfig(context.Context, *a2a.DeleteTaskPushConfigRequest) error {
	return a2a.ErrPushNotificationNotSupported
}

func (h a2aHandler) GetExtendedAgentCard(context.Context, *a2a.GetExtendedAgentCardRequest) (*a2a.AgentCard, error) {
	return nil, a2a.ErrUnsupportedOperation
}
