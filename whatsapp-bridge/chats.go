package main

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

// ChatListItem is one 1:1 chat with the phone number of the other person. WhatsApp now
// often uses a hidden id (@lid) instead of the number; Phone is then looked up in the
// LID map, so callers can match chats to their own contacts by number.
type ChatListItem struct {
	JID             string     `json:"jid"`
	Name            string     `json:"name"`
	Phone           string     `json:"phone"`
	LastMessageTime *time.Time `json:"last_message_time"`
	MessageCount    int        `json:"message_count"`
}

type ChatListResponse struct {
	Success bool           `json:"success"`
	Message string         `json:"message,omitempty"`
	Chats   []ChatListItem `json:"chats"`
}

// parseStoredTime reads a timestamp as SQLite gives it back from an aggregate (text).
func parseStoredTime(value string) *time.Time {
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, value); err == nil {
			return &t
		}
	}
	return nil
}

// phoneForChat gives the phone number (digits) of a 1:1 chat, or "" when unknown.
func phoneForChat(client *whatsmeow.Client, jid types.JID) string {
	switch jid.Server {
	case types.DefaultUserServer:
		return jid.User
	case types.HiddenUserServer:
		pn, err := client.Store.LIDs.GetPNForLID(context.Background(), jid)
		if err == nil && !pn.IsEmpty() {
			return pn.User
		}
	}
	return ""
}

func (store *MessageStore) listDirectChats() ([]ChatListItem, error) {
	rows, err := store.db.Query(`
		SELECT c.jid, COALESCE(c.name, ''), MAX(m.timestamp), COUNT(m.id)
		FROM chats c LEFT JOIN messages m ON m.chat_jid = c.jid
		WHERE c.jid LIKE '%@s.whatsapp.net' OR c.jid LIKE '%@lid'
		GROUP BY c.jid
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	chats := make([]ChatListItem, 0)
	for rows.Next() {
		var chat ChatListItem
		var last sql.NullString
		if err := rows.Scan(&chat.JID, &chat.Name, &last, &chat.MessageCount); err != nil {
			return nil, err
		}
		if last.Valid {
			chat.LastMessageTime = parseStoredTime(last.String)
		}
		chats = append(chats, chat)
	}
	return chats, rows.Err()
}

// SentMedia is the uploaded file of a sent photo (empty for a text message).
type SentMedia struct {
	Type, Filename, URL                 string
	MediaKey, FileSHA256, FileEncSHA256 []byte
	FileLength                          uint64
}

// storeSentMessage keeps a message we sent, which WhatsApp does not echo back as an
// event, so it shows up in the history like one sent from the phone.
func (store *MessageStore) storeSentMessage(sent *SentMessage, sender, content string, media SentMedia) error {
	if _, err := store.db.Exec("INSERT OR IGNORE INTO chats (jid, name, last_message_time) VALUES (?, '', ?)", sent.ChatJID, sent.Timestamp); err != nil {
		return err
	}
	if _, err := store.db.Exec("UPDATE chats SET last_message_time = ? WHERE jid = ? AND (last_message_time IS NULL OR last_message_time < ?)", sent.Timestamp, sent.ChatJID, sent.Timestamp); err != nil {
		return err
	}
	return store.StoreMessage(sent.ID, sent.ChatJID, sender, content, sent.Timestamp, true,
		media.Type, media.Filename, media.URL, media.MediaKey, media.FileSHA256, media.FileEncSHA256, media.FileLength)
}

func registerChatHandlers(client *whatsmeow.Client, messageStore *MessageStore) {
	// GET /api/chats: all 1:1 chats (no groups, broadcasts or status) with the phone number.
	http.HandleFunc("/api/chats", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, ChatListResponse{Message: "Method not allowed", Chats: []ChatListItem{}})
			return
		}
		chats, err := messageStore.listDirectChats()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, ChatListResponse{Message: err.Error(), Chats: []ChatListItem{}})
			return
		}
		for i := range chats {
			if jid, err := types.ParseJID(chats[i].JID); err == nil {
				chats[i].Phone = phoneForChat(client, jid)
				if chats[i].Name == "" || chats[i].Name == jid.User {
					if contact, err := client.Store.Contacts.GetContact(context.Background(), jid); err == nil {
						chats[i].Name = strings.TrimSpace(firstNonEmpty(contact.FullName, contact.PushName, contact.BusinessName))
					}
				}
			}
		}
		writeJSON(w, http.StatusOK, ChatListResponse{Success: true, Chats: chats})
	})
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func chatDiscoveryEndpoints() []APIEndpoint {
	return []APIEndpoint{
		{
			Path:        "/api/chats",
			Method:      "GET",
			Description: "List 1:1 chats with the phone number of the other person (also for @lid chats)",
		},
	}
}
