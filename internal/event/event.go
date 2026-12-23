package event

import "time"

type Kind string

const (
	KindMessage      Kind = "message"
	KindTimer        Kind = "timer"
	KindNotification Kind = "notification"
)

type Address struct {
	Connector string `json:"connector"`
	Channel   string `json:"channel"`
	Thread    string `json:"thread,omitempty"`
}

type Actor struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`

	Person string `json:"person,omitempty"`
}

type Event struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Kind   Kind   `json:"kind"`
	Actor  Actor  `json:"actor"`

	Origin Address `json:"origin"`

	MessageID string `json:"messageId,omitempty"`

	InReplyTo string `json:"inReplyTo,omitempty"`

	Content  string    `json:"content"`
	Received time.Time `json:"received"`

	// Shared-space channel IDs the message was said in: the channel, plus its parent for a thread. Empty for a DM or a non-connector event.
	Rooms []string `json:"rooms,omitempty"`
}

func ReplyKey(addr Address, msgID string) string {
	return "reply:" + addr.Connector + ":" + addr.Channel + ":" + msgID
}

func ActorKey(addr Address, actorID string) string {
	return "actor:" + addr.Connector + ":" + addr.Channel + ":" + actorID
}

func PersonKey(person string) string { return "person:" + person }

func (e Event) ResumeKeys() []string {
	if e.Kind != KindMessage || e.Actor.ID == "" {
		return nil
	}
	var keys []string
	if e.InReplyTo != "" {
		keys = append(keys, ReplyKey(e.Origin, e.InReplyTo))
	}
	keys = append(keys, ActorKey(e.Origin, e.Actor.ID))
	if e.Actor.Person != "" {
		keys = append(keys, PersonKey(e.Actor.Person))
	}
	return keys
}
