package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	_ "github.com/mattn/go-sqlite3"
	"github.com/mdp/qrterminal"
	qrcode "github.com/skip2/go-qrcode"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// AuthState holds the current authentication state for web UI
type AuthState struct {
	mu            sync.RWMutex
	qrCode        string
	qrGeneratedAt time.Time
	authenticated bool
}

// Global auth state
var authState = &AuthState{}
var appLogger waLog.Logger
var qrPairingMu sync.Mutex

func startQRPairing(client *whatsmeow.Client, logger waLog.Logger) {
	if client == nil {
		return
	}

	qrPairingMu.Lock()
	defer qrPairingMu.Unlock()

	if client.IsConnected() {
		client.Disconnect()
	}

	qrChan, _ := client.GetQRChannel(context.Background())
	if err := client.Connect(); err != nil {
		logger.Errorf("Failed to connect for QR pairing: %v", err)
		return
	}

	go func() {
		for evt := range qrChan {
			switch evt.Event {
			case "code":
				authState.SetQRCode(evt.Code)
				fmt.Println("\nScan this QR code with your WhatsApp app:")
				fmt.Println("Or open http://localhost:8080/auth-whatsapp in your browser")
				qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
			case "success":
				authState.SetAuthenticated()
				return
			case "err-client-outdated":
				logger.Errorf("WhatsApp client outdated - rebuild with latest whatsmeow")
				authState.SetUnauthenticated()
				return
			}
		}
	}()
}

// SetQRCode updates the current QR code (thread-safe)
func (a *AuthState) SetQRCode(code string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.qrCode = code
	a.qrGeneratedAt = time.Now()
	a.authenticated = false
}

// SetAuthenticated marks authentication as complete (thread-safe)
func (a *AuthState) SetAuthenticated() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.authenticated = true
	a.qrCode = ""
}

// SetUnauthenticated clears authentication state (thread-safe)
func (a *AuthState) SetUnauthenticated() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.authenticated = false
	a.qrCode = ""
}

// GetState returns the current state (thread-safe)
func (a *AuthState) GetState() (qrCode string, authenticated bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.qrCode, a.authenticated
}

// GetQRAge returns the age of the current QR code in seconds (thread-safe)
func (a *AuthState) GetQRAge() int {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.qrCode == "" || a.qrGeneratedAt.IsZero() {
		return 0
	}
	return int(time.Since(a.qrGeneratedAt).Seconds())
}

// Message represents a chat message for our client
type Message struct {
	Time      time.Time
	Sender    string
	Content   string
	IsFromMe  bool
	MediaType string
	Filename  string
}

// Database handler for storing message history
type MessageStore struct {
	db *sql.DB
}

// Initialize message store
func NewMessageStore() (*MessageStore, error) {
	// Create directory for database if it doesn't exist
	if err := os.MkdirAll("store", 0755); err != nil {
		return nil, fmt.Errorf("failed to create store directory: %v", err)
	}

	// Open SQLite database for messages
	db, err := sql.Open("sqlite3", "file:store/messages.db?_foreign_keys=on")
	if err != nil {
		return nil, fmt.Errorf("failed to open message database: %v", err)
	}

	// Create tables if they don't exist
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS chats (
			jid TEXT PRIMARY KEY,
			name TEXT,
			last_message_time TIMESTAMP
		);
		
		CREATE TABLE IF NOT EXISTS messages (
			id TEXT,
			chat_jid TEXT,
			sender TEXT,
			content TEXT,
			timestamp TIMESTAMP,
			is_from_me BOOLEAN,
			media_type TEXT,
			filename TEXT,
			url TEXT,
			media_key BLOB,
			file_sha256 BLOB,
			file_enc_sha256 BLOB,
			file_length INTEGER,
			PRIMARY KEY (id, chat_jid),
			FOREIGN KEY (chat_jid) REFERENCES chats(jid)
		);

		-- Messages of a chat by time: /api/messages?chat_jid= and /api/chats.
		CREATE INDEX IF NOT EXISTS messages_chat_time ON messages (chat_jid, timestamp);
	`)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create tables: %v", err)
	}

	return &MessageStore{db: db}, nil
}

// Close the database connection
func (store *MessageStore) Close() error {
	return store.db.Close()
}

// Store a chat in the database
func (store *MessageStore) StoreChat(jid, name string, lastMessageTime time.Time) error {
	_, err := store.db.Exec(
		"INSERT OR REPLACE INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)",
		jid, name, lastMessageTime,
	)
	return err
}

// Store a message in the database
func (store *MessageStore) StoreMessage(id, chatJID, sender, content string, timestamp time.Time, isFromMe bool,
	mediaType, filename, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	// Only store if there's actual content or media
	if content == "" && mediaType == "" {
		return nil
	}

	_, err := store.db.Exec(
		`INSERT OR REPLACE INTO messages 
		(id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length) 
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, chatJID, sender, content, timestamp, isFromMe, mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength,
	)
	return err
}

// Get messages from a chat
func (store *MessageStore) GetMessages(chatJID string, limit int) ([]Message, error) {
	rows, err := store.db.Query(
		"SELECT sender, content, timestamp, is_from_me, media_type, filename FROM messages WHERE chat_jid = ? ORDER BY timestamp DESC LIMIT ?",
		chatJID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []Message
	for rows.Next() {
		var msg Message
		var timestamp time.Time
		err := rows.Scan(&msg.Sender, &msg.Content, &timestamp, &msg.IsFromMe, &msg.MediaType, &msg.Filename)
		if err != nil {
			return nil, err
		}
		msg.Time = timestamp
		messages = append(messages, msg)
	}

	return messages, nil
}

// Get all chats
func (store *MessageStore) GetChats() (map[string]time.Time, error) {
	rows, err := store.db.Query("SELECT jid, last_message_time FROM chats ORDER BY last_message_time DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	chats := make(map[string]time.Time)
	for rows.Next() {
		var jid string
		var lastMessageTime time.Time
		err := rows.Scan(&jid, &lastMessageTime)
		if err != nil {
			return nil, err
		}
		chats[jid] = lastMessageTime
	}

	return chats, nil
}

// GetAllMessagesWithPagination retrieves paginated messages from all chats
func (store *MessageStore) GetAllMessagesWithPagination(page, limit int) ([]MessageListItem, int, error) {
	// Calculate offset
	offset := (page - 1) * limit

	// Get total count
	var total int
	err := store.db.QueryRow("SELECT COUNT(*) FROM messages").Scan(&total)
	if err != nil {
		return nil, 0, err
	}

	// Get paginated messages with chat names
	query := `
		SELECT
			m.id,
			m.chat_jid,
			COALESCE(c.name, m.chat_jid) as chat_name,
			m.sender,
			m.content,
			m.timestamp,
			m.is_from_me,
			COALESCE(m.media_type, '') as media_type,
			COALESCE(m.filename, '') as filename
		FROM messages m
		LEFT JOIN chats c ON m.chat_jid = c.jid
		ORDER BY m.timestamp DESC
		LIMIT ? OFFSET ?
	`

	rows, err := store.db.Query(query, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var messages []MessageListItem
	for rows.Next() {
		var msg MessageListItem
		err := rows.Scan(
			&msg.ID,
			&msg.ChatJID,
			&msg.ChatName,
			&msg.Sender,
			&msg.Content,
			&msg.Timestamp,
			&msg.IsFromMe,
			&msg.MediaType,
			&msg.Filename,
		)
		if err != nil {
			return nil, 0, err
		}
		messages = append(messages, msg)
	}

	return messages, total, nil
}

// GetMessageDetail retrieves detailed information about a specific message
func (store *MessageStore) GetMessageDetail(messageID, chatJID string) (*MessageDetailResponse, error) {
	query := `
		SELECT
			m.id,
			m.chat_jid,
			COALESCE(c.name, m.chat_jid) as chat_name,
			m.sender,
			m.content,
			m.timestamp,
			m.is_from_me,
			COALESCE(m.media_type, '') as media_type,
			COALESCE(m.filename, '') as filename,
			COALESCE(m.url, '') as url,
			m.media_key,
			m.file_sha256,
			m.file_enc_sha256,
			m.file_length
		FROM messages m
		LEFT JOIN chats c ON m.chat_jid = c.jid
		WHERE m.id = ? AND m.chat_jid = ?
	`

	var detail MessageDetailResponse
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64
	var url string

	err := store.db.QueryRow(query, messageID, chatJID).Scan(
		&detail.ID,
		&detail.ChatJID,
		&detail.ChatName,
		&detail.Sender,
		&detail.Content,
		&detail.Timestamp,
		&detail.IsFromMe,
		&detail.MediaType,
		&detail.Filename,
		&url,
		&mediaKey,
		&fileSHA256,
		&fileEncSHA256,
		&fileLength,
	)

	if err != nil {
		return nil, err
	}

	detail.Success = true
	detail.MediaURL = url

	// Determine chat type
	if strings.Contains(chatJID, "@g.us") {
		detail.ChatType = "group"
	} else {
		detail.ChatType = "individual"
	}

	// Check if media file is downloaded
	if detail.MediaType != "" && detail.Filename != "" {
		chatDir := fmt.Sprintf("store/%s", strings.ReplaceAll(chatJID, ":", "_"))
		localPath := fmt.Sprintf("%s/%s", chatDir, detail.Filename)

		if absPath, err := filepath.Abs(localPath); err == nil {
			if _, err := os.Stat(localPath); err == nil {
				detail.IsDownloaded = true
				detail.LocalPath = absPath
			}
		}
	}

	return &detail, nil
}

// GetChatInfo retrieves information about a chat
func (store *MessageStore) GetChatInfo(chatJID string) (string, error) {
	var name string
	err := store.db.QueryRow("SELECT name FROM chats WHERE jid = ?", chatJID).Scan(&name)
	if err != nil {
		return "", err
	}
	return name, nil
}

// GetContactMessageStats retrieves message statistics for a specific contact
func (store *MessageStore) GetContactMessageStats(contactJID string) (ContactMessageStats, error) {
	var stats ContactMessageStats

	// Get total, sent, and received message counts, plus last message time
	query := `
		SELECT
			COUNT(*) as total,
			SUM(CASE WHEN is_from_me = 1 THEN 1 ELSE 0 END) as sent,
			SUM(CASE WHEN is_from_me = 0 THEN 1 ELSE 0 END) as received,
			MAX(timestamp) as last_message
		FROM messages
		WHERE chat_jid = ?
	`

	var lastMessagePtr *time.Time
	err := store.db.QueryRow(query, contactJID).Scan(
		&stats.TotalMessages,
		&stats.SentMessages,
		&stats.ReceivedMessages,
		&lastMessagePtr,
	)

	if err != nil {
		return stats, err
	}

	if lastMessagePtr != nil {
		stats.LastMessageTime = *lastMessagePtr
	}

	return stats, nil
}

// GetAllContactStats retrieves message statistics for all contacts efficiently
func (store *MessageStore) GetAllContactStats() (map[string]ContactMessageStats, error) {
	statsMap := make(map[string]ContactMessageStats)

	query := `
		SELECT
			chat_jid,
			COUNT(*) as total,
			SUM(CASE WHEN is_from_me = 1 THEN 1 ELSE 0 END) as sent,
			SUM(CASE WHEN is_from_me = 0 THEN 1 ELSE 0 END) as received,
			MAX(timestamp) as last_message
		FROM messages
		GROUP BY chat_jid
	`

	rows, err := store.db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var chatJID string
		var stats ContactMessageStats
		var lastMessagePtr *time.Time

		err := rows.Scan(
			&chatJID,
			&stats.TotalMessages,
			&stats.SentMessages,
			&stats.ReceivedMessages,
			&lastMessagePtr,
		)

		if err != nil {
			continue
		}

		if lastMessagePtr != nil {
			stats.LastMessageTime = *lastMessagePtr
		}

		statsMap[chatJID] = stats
	}

	return statsMap, nil
}

// Extract text content from a message
func extractTextContent(msg *waProto.Message) string {
	if msg == nil {
		return ""
	}

	// Try to get text content
	if text := msg.GetConversation(); text != "" {
		return text
	} else if extendedText := msg.GetExtendedTextMessage(); extendedText != nil {
		return extendedText.GetText()
	}

	// The text sent along with a photo, video or document
	if img := msg.GetImageMessage(); img != nil {
		return img.GetCaption()
	} else if vid := msg.GetVideoMessage(); vid != nil {
		return vid.GetCaption()
	} else if doc := msg.GetDocumentMessage(); doc != nil {
		return doc.GetCaption()
	}
	return ""
}

// SendMessageResponse represents the response for the send message API
type SendMessageResponse struct {
	Success   bool       `json:"success"`
	Message   string     `json:"message"`
	ID        string     `json:"id,omitempty"`
	ChatJID   string     `json:"chat_jid,omitempty"`
	Timestamp *time.Time `json:"timestamp,omitempty"`
}

// SentMessage is what WhatsApp gave back for a message we sent.
type SentMessage struct {
	ID        string
	ChatJID   string
	Timestamp time.Time
}

// SendMessageRequest represents the request body for the send message API
type SendMessageRequest struct {
	Recipient string `json:"recipient"`
	Message   string `json:"message"`
	MediaPath string `json:"media_path,omitempty"`
}

// MessageListItem represents a message in the list response
type MessageListItem struct {
	ID          string    `json:"id"`
	ChatJID     string    `json:"chat_jid"`
	ChatName    string    `json:"chat_name"`
	Sender      string    `json:"sender"`
	Content     string    `json:"content"`
	Timestamp   time.Time `json:"timestamp"`
	IsFromMe    bool      `json:"is_from_me"`
	MediaType   string    `json:"media_type,omitempty"`
	Filename    string    `json:"filename,omitempty"`
}

// PaginationMetadata represents pagination information
type PaginationMetadata struct {
	Page       int `json:"page"`
	Limit      int `json:"limit"`
	Total      int `json:"total"`
	TotalPages int `json:"total_pages"`
}

// MessageListResponse represents the response for the message list API
type MessageListResponse struct {
	Success    bool                 `json:"success"`
	Messages   []MessageListItem    `json:"messages"`
	Pagination PaginationMetadata   `json:"pagination"`
}

// MessageDetailResponse represents the detailed response for a single message
type MessageDetailResponse struct {
	Success         bool      `json:"success"`
	Message         string    `json:"message,omitempty"`
	ID              string    `json:"id,omitempty"`
	ChatJID         string    `json:"chat_jid,omitempty"`
	ChatName        string    `json:"chat_name,omitempty"`
	ChatType        string    `json:"chat_type,omitempty"`
	Sender          string    `json:"sender,omitempty"`
	SenderName      string    `json:"sender_name,omitempty"`
	Content         string    `json:"content,omitempty"`
	Timestamp       time.Time `json:"timestamp,omitempty"`
	IsFromMe        bool      `json:"is_from_me"`
	MediaType       string    `json:"media_type,omitempty"`
	Filename        string    `json:"filename,omitempty"`
	MediaURL        string    `json:"media_url,omitempty"`
	IsDownloaded    bool      `json:"is_downloaded"`
	LocalPath       string    `json:"local_path,omitempty"`
}

// ContactMessageStats represents message statistics for a contact
type ContactMessageStats struct {
	TotalMessages    int       `json:"total_messages"`
	SentMessages     int       `json:"sent_messages"`
	ReceivedMessages int       `json:"received_messages"`
	LastMessageTime  time.Time `json:"last_message_time,omitempty"`
}

// ContactListItem represents a contact in the list response
type ContactListItem struct {
	JID          string              `json:"jid"`
	PhoneNumber  string              `json:"phone_number"`
	FullName     string              `json:"full_name"`
	FirstName    string              `json:"first_name,omitempty"`
	PushName     string              `json:"push_name,omitempty"`
	BusinessName string              `json:"business_name,omitempty"`
	MessageStats ContactMessageStats `json:"message_stats"`
}

// ContactListResponse represents the response for the contacts list API
type ContactListResponse struct {
	Success    bool                `json:"success"`
	Contacts   []ContactListItem   `json:"contacts"`
	Pagination PaginationMetadata  `json:"pagination"`
}

// ContactDetailResponse represents the detailed response for a single contact
type ContactDetailResponse struct {
	Success      bool                `json:"success"`
	Message      string              `json:"message,omitempty"`
	JID          string              `json:"jid,omitempty"`
	PhoneNumber  string              `json:"phone_number,omitempty"`
	FullName     string              `json:"full_name,omitempty"`
	FirstName    string              `json:"first_name,omitempty"`
	PushName     string              `json:"push_name,omitempty"`
	BusinessName string              `json:"business_name,omitempty"`
	MessageStats ContactMessageStats `json:"message_stats"`
}

// Function to send a WhatsApp message
func sendWhatsAppMessage(client *whatsmeow.Client, recipient string, message string, mediaPath string) (bool, string, *SentMessage) {
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp", nil
	}

	recipientJID, err := parseRecipient(recipient)
	if err != nil {
		return false, fmt.Sprintf("Error parsing JID: %v", err), nil
	}

	msg := &waProto.Message{}

	// Check if we have media to send
	if mediaPath != "" {
		// Read media file
		mediaData, err := os.ReadFile(mediaPath)
		if err != nil {
			return false, fmt.Sprintf("Error reading media file: %v", err), nil
		}

		// Determine media type and mime type based on file extension
		fileExt := strings.ToLower(mediaPath[strings.LastIndex(mediaPath, ".")+1:])
		var mediaType whatsmeow.MediaType
		var mimeType string

		// Handle different media types
		switch fileExt {
		// Image types
		case "jpg", "jpeg":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/jpeg"
		case "png":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/png"
		case "gif":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/gif"
		case "webp":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/webp"

		// Audio types
		case "ogg":
			mediaType = whatsmeow.MediaAudio
			mimeType = "audio/ogg; codecs=opus"

		// Video types
		case "mp4":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/mp4"
		case "avi":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/avi"
		case "mov":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/quicktime"

		// Document types (for any other file type)
		default:
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/octet-stream"
		}

		// Upload media to WhatsApp servers
		resp, err := client.Upload(context.Background(), mediaData, mediaType)
		if err != nil {
			return false, fmt.Sprintf("Error uploading media: %v", err), nil
		}

		fmt.Println("Media uploaded", resp)

		// Create the appropriate message type based on media type
		switch mediaType {
		case whatsmeow.MediaImage:
			msg.ImageMessage = &waProto.ImageMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case whatsmeow.MediaAudio:
			// Handle ogg audio files
			var seconds uint32 = 30 // Default fallback
			var waveform []byte = nil

			// Try to analyze the ogg file
			if strings.Contains(mimeType, "ogg") {
				analyzedSeconds, analyzedWaveform, err := analyzeOggOpus(mediaData)
				if err == nil {
					seconds = analyzedSeconds
					waveform = analyzedWaveform
				} else {
					return false, fmt.Sprintf("Failed to analyze Ogg Opus file: %v", err), nil
				}
			} else {
				fmt.Printf("Not an Ogg Opus file: %s\n", mimeType)
			}

			msg.AudioMessage = &waProto.AudioMessage{
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
				Seconds:       proto.Uint32(seconds),
				PTT:           proto.Bool(true),
				Waveform:      waveform,
			}
		case whatsmeow.MediaVideo:
			msg.VideoMessage = &waProto.VideoMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case whatsmeow.MediaDocument:
			msg.DocumentMessage = &waProto.DocumentMessage{
				Title:         proto.String(mediaPath[strings.LastIndex(mediaPath, "/")+1:]),
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		}
	} else {
		msg.Conversation = proto.String(message)
	}

	// Send message
	resp, err := client.SendMessage(context.Background(), recipientJID, msg)

	if err != nil {
		return false, fmt.Sprintf("Error sending message: %v", err), nil
	}

	return true, fmt.Sprintf("Message sent to %s", recipient), &SentMessage{ID: resp.ID, ChatJID: recipientJID.String(), Timestamp: resp.Timestamp}
}

// Extract media info from a message
func extractMediaInfo(msg *waProto.Message) (mediaType string, filename string, url string, mediaKey []byte, fileSHA256 []byte, fileEncSHA256 []byte, fileLength uint64) {
	if msg == nil {
		return "", "", "", nil, nil, nil, 0
	}

	if eph := msg.GetEphemeralMessage(); eph != nil {
		return extractMediaInfo(eph.GetMessage())
	}
	if vo := msg.GetViewOnceMessage(); vo != nil {
		return extractMediaInfo(vo.GetMessage())
	}
	if vo2 := msg.GetViewOnceMessageV2(); vo2 != nil {
		return extractMediaInfo(vo2.GetMessage())
	}
	if dsm := msg.GetDeviceSentMessage(); dsm != nil {
		return extractMediaInfo(dsm.GetMessage())
	}
	if dwc := msg.GetDocumentWithCaptionMessage(); dwc != nil {
		return extractMediaInfo(dwc.GetMessage())
	}
	if acm := msg.GetAssociatedChildMessage(); acm != nil {
		return extractMediaInfo(acm.GetMessage())
	}

	mediaURL := func(u, directPath string) string {
		if u != "" {
			return u
		}
		if directPath != "" {
			return "https://mmg.whatsapp.net" + directPath
		}
		return ""
	}

	// Check for image message
	if img := msg.GetImageMessage(); img != nil {
		return "image", "image_" + time.Now().Format("20060102_150405") + ".jpg",
			mediaURL(img.GetURL(), img.GetDirectPath()), img.GetMediaKey(), img.GetFileSHA256(), img.GetFileEncSHA256(), img.GetFileLength()
	}

	// Check for video message
	if vid := msg.GetVideoMessage(); vid != nil {
		return "video", "video_" + time.Now().Format("20060102_150405") + ".mp4",
			mediaURL(vid.GetURL(), vid.GetDirectPath()), vid.GetMediaKey(), vid.GetFileSHA256(), vid.GetFileEncSHA256(), vid.GetFileLength()
	}

	// Check for audio message
	if aud := msg.GetAudioMessage(); aud != nil {
		return "audio", "audio_" + time.Now().Format("20060102_150405") + ".ogg",
			mediaURL(aud.GetURL(), aud.GetDirectPath()), aud.GetMediaKey(), aud.GetFileSHA256(), aud.GetFileEncSHA256(), aud.GetFileLength()
	}

	// Check for document message
	if doc := msg.GetDocumentMessage(); doc != nil {
		filename := doc.GetFileName()
		if filename == "" {
			filename = "document_" + time.Now().Format("20060102_150405")
		}
		return "document", filename,
			mediaURL(doc.GetURL(), doc.GetDirectPath()), doc.GetMediaKey(), doc.GetFileSHA256(), doc.GetFileEncSHA256(), doc.GetFileLength()
	}

	return "", "", "", nil, nil, nil, 0
}

// Handle regular incoming messages with media support
func handleMessage(client *whatsmeow.Client, messageStore *MessageStore, msg *events.Message, logger waLog.Logger) {
	// Save message to database
	chatJID := msg.Info.Chat.String()
	sender := msg.Info.Sender.User

	// Get appropriate chat name (pass nil for conversation since we don't have one for regular messages)
	name := GetChatName(client, messageStore, msg.Info.Chat, chatJID, nil, sender, logger)

	// Update chat in database with the message timestamp (keeps last message time updated)
	err := messageStore.StoreChat(chatJID, name, msg.Info.Timestamp)
	if err != nil {
		logger.Warnf("Failed to store chat: %v", err)
	}

	// Extract text content
	content := extractTextContent(msg.Message)

	// Extract media info
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength := extractMediaInfo(msg.Message)

	// Skip if there's no content and no media
	if content == "" && mediaType == "" {
		return
	}

	// Store message in database
	err = messageStore.StoreMessage(
		msg.Info.ID,
		chatJID,
		sender,
		content,
		msg.Info.Timestamp,
		msg.Info.IsFromMe,
		mediaType,
		filename,
		url,
		mediaKey,
		fileSHA256,
		fileEncSHA256,
		fileLength,
	)

	if err != nil {
		logger.Warnf("Failed to store message: %v", err)
	} else {
		// Log message reception
		timestamp := msg.Info.Timestamp.Format("2006-01-02 15:04:05")
		direction := "←"
		if msg.Info.IsFromMe {
			direction = "→"
		}

		// Log based on message type
		if mediaType != "" {
			fmt.Printf("[%s] %s %s: [%s: %s] %s\n", timestamp, direction, sender, mediaType, filename, content)
		} else if content != "" {
			fmt.Printf("[%s] %s %s: %s\n", timestamp, direction, sender, content)
		}
	}
}

// DownloadMediaRequest represents the request body for the download media API
type DownloadMediaRequest struct {
	MessageID string `json:"message_id"`
	ChatJID   string `json:"chat_jid"`
}

// DownloadMediaResponse represents the response for the download media API
type DownloadMediaResponse struct {
	Success  bool   `json:"success"`
	Message  string `json:"message"`
	Filename string `json:"filename,omitempty"`
	Path     string `json:"path,omitempty"`
	MediaURL string `json:"media_url,omitempty"`
}

// Store additional media info in the database
func (store *MessageStore) StoreMediaInfo(id, chatJID, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	_, err := store.db.Exec(
		"UPDATE messages SET url = ?, media_key = ?, file_sha256 = ?, file_enc_sha256 = ?, file_length = ? WHERE id = ? AND chat_jid = ?",
		url, mediaKey, fileSHA256, fileEncSHA256, fileLength, id, chatJID,
	)
	return err
}

// Get media info from the database
func (store *MessageStore) GetMediaInfo(id, chatJID string) (string, string, string, []byte, []byte, []byte, uint64, error) {
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64

	err := store.db.QueryRow(
		"SELECT media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length FROM messages WHERE id = ? AND chat_jid = ?",
		id, chatJID,
	).Scan(&mediaType, &filename, &url, &mediaKey, &fileSHA256, &fileEncSHA256, &fileLength)

	return mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err
}

// MediaDownloader implements the whatsmeow.DownloadableMessage interface
type MediaDownloader struct {
	URL           string
	DirectPath    string
	MediaKey      []byte
	FileLength    uint64
	FileSHA256    []byte
	FileEncSHA256 []byte
	MediaType     whatsmeow.MediaType
}

// GetDirectPath implements the DownloadableMessage interface
func (d *MediaDownloader) GetDirectPath() string {
	return d.DirectPath
}

// GetURL implements the DownloadableMessage interface
func (d *MediaDownloader) GetURL() string {
	return d.URL
}

// GetMediaKey implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaKey() []byte {
	return d.MediaKey
}

// GetFileLength implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileLength() uint64 {
	return d.FileLength
}

// GetFileSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileSHA256() []byte {
	return d.FileSHA256
}

// GetFileEncSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileEncSHA256() []byte {
	return d.FileEncSHA256
}

// GetMediaType implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaType() whatsmeow.MediaType {
	return d.MediaType
}

// Function to download media from a message
func downloadMedia(client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string) (bool, string, string, string, error) {
	// Query the database for the message
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64
	var err error

	// First, check if we already have this file
	chatDir := fmt.Sprintf("store/%s", strings.ReplaceAll(chatJID, ":", "_"))
	localPath := ""

	// Get media info from the database
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err = messageStore.GetMediaInfo(messageID, chatJID)

	if err != nil {
		// Try to get basic info if extended info isn't available
		err = messageStore.db.QueryRow(
			"SELECT media_type, filename FROM messages WHERE id = ? AND chat_jid = ?",
			messageID, chatJID,
		).Scan(&mediaType, &filename)

		if err != nil {
			return false, "", "", "", fmt.Errorf("failed to find message: %v", err)
		}
	}

	// Check if this is a media message
	if mediaType == "" {
		return false, "", "", "", fmt.Errorf("not a media message")
	}

	// Create directory for the chat if it doesn't exist
	if err := os.MkdirAll(chatDir, 0755); err != nil {
		return false, "", "", "", fmt.Errorf("failed to create chat directory: %v", err)
	}

	// Generate a local path for the file. The stored name is made from the time the
	// message was stored, which many messages of one history sync share: the message id
	// keeps each file apart (otherwise an existing file of another message is returned).
	filename = messageID + "_" + filepath.Base(filename)
	localPath = fmt.Sprintf("%s/%s", chatDir, filename)

	// Get absolute path
	absPath, err := filepath.Abs(localPath)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to get absolute path: %v", err)
	}

	// Check if file already exists
	if _, err := os.Stat(localPath); err == nil {
		// File exists, return it
		return true, mediaType, filename, absPath, nil
	}

	// If we don't have all the media info we need, we can't download
	if url == "" || len(mediaKey) == 0 || len(fileSHA256) == 0 || len(fileEncSHA256) == 0 || fileLength == 0 {
		return false, "", "", "", fmt.Errorf("incomplete media information for download")
	}

	fmt.Printf("Attempting to download media for message %s in chat %s...\n", messageID, chatJID)

	// Extract direct path from URL
	directPath := extractDirectPathFromURL(url)

	// Create a downloader that implements DownloadableMessage
	var waMediaType whatsmeow.MediaType
	switch mediaType {
	case "image":
		waMediaType = whatsmeow.MediaImage
	case "video":
		waMediaType = whatsmeow.MediaVideo
	case "audio":
		waMediaType = whatsmeow.MediaAudio
	case "document":
		waMediaType = whatsmeow.MediaDocument
	default:
		return false, "", "", "", fmt.Errorf("unsupported media type: %s", mediaType)
	}

	downloader := &MediaDownloader{
		URL:           url,
		DirectPath:    directPath,
		MediaKey:      mediaKey,
		FileLength:    fileLength,
		FileSHA256:    fileSHA256,
		FileEncSHA256: fileEncSHA256,
		MediaType:     waMediaType,
	}

	// Download the media using whatsmeow client, falling back to phone media retry on expired URLs
	mediaData, err := downloadWithMediaRetry(context.Background(), client, messageStore, messageID, chatJID, downloader)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to download media: %v", err)
	}

	// Save the downloaded media to file
	if err := os.WriteFile(localPath, mediaData, 0644); err != nil {
		return false, "", "", "", fmt.Errorf("failed to save media file: %v", err)
	}

	fmt.Printf("Successfully downloaded %s media to %s (%d bytes)\n", mediaType, absPath, len(mediaData))
	return true, mediaType, filename, absPath, nil
}

// Extract direct path from a WhatsApp media URL
func extractDirectPathFromURL(url string) string {
	// The direct path is typically in the URL, we need to extract it
	// Example URL: https://mmg.whatsapp.net/v/t62.7118-24/13812002_698058036224062_3424455886509161511_n.enc?ccb=11-4&oh=...

	// Find the path part after the domain
	parts := strings.SplitN(url, ".net/", 2)
	if len(parts) < 2 {
		return url // Return original URL if parsing fails
	}

	// Keep the query: it holds the signed parameters (oh, oe) WhatsApp checks, and
	// whatsmeow appends "&hash=..." to the direct path. Without it every download is a 403.
	return "/" + parts[1]
}

// getAllContactsWithStats fetches all contacts from WhatsApp and enriches them with message statistics
func getAllContactsWithStats(client *whatsmeow.Client, messageStore *MessageStore) ([]ContactListItem, error) {
	if client == nil || client.Store == nil || client.Store.ID == nil {
		return nil, fmt.Errorf("not connected to WhatsApp")
	}

	// Get all contacts from WhatsApp
	contacts, err := client.Store.Contacts.GetAllContacts(context.Background())
	if err != nil {
		return nil, fmt.Errorf("failed to get contacts: %v", err)
	}

	// Get all contact stats from database in one query (efficient)
	statsMap, err := messageStore.GetAllContactStats()
	if err != nil {
		return nil, fmt.Errorf("failed to get contact stats: %v", err)
	}

	// Build contact list
	var contactList []ContactListItem
	for jid, contact := range contacts {
		// Skip groups from contacts list (they have @g.us in JID)
		if strings.Contains(jid.String(), "@g.us") {
			continue
		}

		item := ContactListItem{
			JID:          jid.String(),
			PhoneNumber:  jid.User,
			FullName:     contact.FullName,
			FirstName:    contact.FirstName,
			PushName:     contact.PushName,
			BusinessName: contact.BusinessName,
		}

		// Add message stats if available
		if stats, ok := statsMap[jid.String()]; ok {
			item.MessageStats = stats
		}

		contactList = append(contactList, item)
	}

	return contactList, nil
}

// filterContacts applies search filter to contacts
func filterContacts(contacts []ContactListItem, search string) []ContactListItem {
	if search == "" {
		return contacts
	}

	search = strings.ToLower(search)
	var filtered []ContactListItem

	for _, contact := range contacts {
		// Search in full name, first name, push name, or phone number
		if strings.Contains(strings.ToLower(contact.FullName), search) ||
			strings.Contains(strings.ToLower(contact.FirstName), search) ||
			strings.Contains(strings.ToLower(contact.PushName), search) ||
			strings.Contains(contact.PhoneNumber, search) {
			filtered = append(filtered, contact)
		}
	}

	return filtered
}

// filterContactsByPhone applies phone number filter to contacts
func filterContactsByPhone(contacts []ContactListItem, phone string) []ContactListItem {
	if phone == "" {
		return contacts
	}

	phone = strings.ToLower(phone)
	var filtered []ContactListItem

	for _, contact := range contacts {
		// Search only in phone number field
		if strings.Contains(strings.ToLower(contact.PhoneNumber), phone) {
			filtered = append(filtered, contact)
		}
	}

	return filtered
}

// sortContacts sorts contacts based on the specified criteria
func sortContacts(contacts []ContactListItem, sortBy string, sortOrder string) {
	switch sortBy {
	case "name":
		if sortOrder == "desc" {
			// Sort by name descending
			for i := 0; i < len(contacts); i++ {
				for j := i + 1; j < len(contacts); j++ {
					name1 := contacts[i].FullName
					if name1 == "" {
						name1 = contacts[i].PhoneNumber
					}
					name2 := contacts[j].FullName
					if name2 == "" {
						name2 = contacts[j].PhoneNumber
					}
					if strings.ToLower(name1) < strings.ToLower(name2) {
						contacts[i], contacts[j] = contacts[j], contacts[i]
					}
				}
			}
		} else {
			// Sort by name ascending (default)
			for i := 0; i < len(contacts); i++ {
				for j := i + 1; j < len(contacts); j++ {
					name1 := contacts[i].FullName
					if name1 == "" {
						name1 = contacts[i].PhoneNumber
					}
					name2 := contacts[j].FullName
					if name2 == "" {
						name2 = contacts[j].PhoneNumber
					}
					if strings.ToLower(name1) > strings.ToLower(name2) {
						contacts[i], contacts[j] = contacts[j], contacts[i]
					}
				}
			}
		}
	case "last_message":
		if sortOrder == "asc" {
			// Sort by last message time ascending
			for i := 0; i < len(contacts); i++ {
				for j := i + 1; j < len(contacts); j++ {
					if contacts[i].MessageStats.LastMessageTime.After(contacts[j].MessageStats.LastMessageTime) {
						contacts[i], contacts[j] = contacts[j], contacts[i]
					}
				}
			}
		} else {
			// Sort by last message time descending (default for time)
			for i := 0; i < len(contacts); i++ {
				for j := i + 1; j < len(contacts); j++ {
					if contacts[i].MessageStats.LastMessageTime.Before(contacts[j].MessageStats.LastMessageTime) {
						contacts[i], contacts[j] = contacts[j], contacts[i]
					}
				}
			}
		}
	case "message_count":
		if sortOrder == "asc" {
			// Sort by message count ascending
			for i := 0; i < len(contacts); i++ {
				for j := i + 1; j < len(contacts); j++ {
					if contacts[i].MessageStats.TotalMessages > contacts[j].MessageStats.TotalMessages {
						contacts[i], contacts[j] = contacts[j], contacts[i]
					}
				}
			}
		} else {
			// Sort by message count descending (default for count)
			for i := 0; i < len(contacts); i++ {
				for j := i + 1; j < len(contacts); j++ {
					if contacts[i].MessageStats.TotalMessages < contacts[j].MessageStats.TotalMessages {
						contacts[i], contacts[j] = contacts[j], contacts[i]
					}
				}
			}
		}
	}
}

// paginateContacts applies pagination to contacts
func paginateContacts(contacts []ContactListItem, page, limit int) []ContactListItem {
	total := len(contacts)
	start := (page - 1) * limit
	end := start + limit

	if start >= total {
		return []ContactListItem{}
	}

	if end > total {
		end = total
	}

	return contacts[start:end]
}

// APIEndpoint represents an API endpoint with its documentation
type APIEndpoint struct {
	Path        string            `json:"path"`
	Method      string            `json:"method"`
	Description string            `json:"description"`
	Parameters  map[string]string `json:"parameters,omitempty"`
}

// Start a REST API server to expose the WhatsApp client functionality
func startRESTServer(client *whatsmeow.Client, messageStore *MessageStore, port int) {
	// API Discovery endpoint
	http.HandleFunc("/api", func(w http.ResponseWriter, r *http.Request) {
		// Only handle exact /api path, not sub-paths
		if r.URL.Path != "/api" && r.URL.Path != "/api/" {
			http.NotFound(w, r)
			return
		}

		endpoints := []APIEndpoint{
			{
				Path:        "/api",
				Method:      "GET",
				Description: "API discovery endpoint - lists all available endpoints",
			},
			{
				Path:        "/api/send",
				Method:      "POST",
				Description: "Send a WhatsApp message or media",
				Parameters: map[string]string{
					"recipient":  "WhatsApp JID of the recipient (required)",
					"message":    "Text message to send (required if no media_path)",
					"media_path": "Local file path to media file (optional)",
				},
			},
			{
				Path:        "/api/download",
				Method:      "POST",
				Description: "Download media from a WhatsApp message",
				Parameters: map[string]string{
					"message_id": "ID of the message containing media (required)",
					"chat_jid":   "WhatsApp JID of the chat (required)",
				},
			},
			{
				Path:        "/api/media/{chat_jid}/{filename}",
				Method:      "GET",
				Description: "Serve downloaded media files via HTTP",
				Parameters: map[string]string{
					"chat_jid": "WhatsApp JID of the chat (in URL path)",
					"filename": "Name of the media file (in URL path)",
				},
			},
			{
				Path:        "/api/messages",
				Method:      "GET",
				Description: "List messages with pagination and optional filtering",
				Parameters: map[string]string{
					"page":     "Page number (default: 1)",
					"limit":    "Items per page, max 100 (default: 50)",
					"chat_jid": "Filter by chat JID (optional)",
					"since":    "ISO-8601 timestamp filter (optional)",
					"before":   "ISO-8601 timestamp filter (optional)",
					"q":        "Search message content (optional)",
				},
			},
			{
				Path:        "/api/message",
				Method:      "GET",
				Description: "Get details of a specific message",
				Parameters: map[string]string{
					"id":       "Message ID (required)",
					"chat_jid": "Chat JID (required)",
				},
			},
			{
				Path:        "/api/contacts",
				Method:      "GET",
				Description: "List all WhatsApp contacts",
			},
			{
				Path:        "/api/contact",
				Method:      "GET",
				Description: "Get details of a specific contact",
				Parameters: map[string]string{
					"jid": "WhatsApp JID of the contact (required)",
				},
			},
			{
				Path:        "/api/sync-history",
				Method:      "POST",
				Description: "Sync message history from WhatsApp",
				Parameters: map[string]string{
					"chat_jid": "Chat JID to sync (required)",
					"count":    "Number of messages to sync (default: 100)",
				},
			},
			{
				Path:        "/api/auth-whatsapp/status",
				Method:      "GET",
				Description: "Get WhatsApp authentication status",
			},
			{
				Path:        "/api/auth-whatsapp/qr.png",
				Method:      "GET",
				Description: "Get QR code image for WhatsApp authentication",
			},
			{
				Path:        "/api/auth-whatsapp/refresh",
				Method:      "POST",
				Description: "Refresh WhatsApp authentication QR code",
			},
			{
				Path:        "/auth-whatsapp",
				Method:      "GET",
				Description: "Web UI for WhatsApp authentication",
			},
		}

		endpoints = append(endpoints, workGroupDiscoveryEndpoints()...)
		endpoints = append(endpoints, profilePictureDiscoveryEndpoints()...)
		endpoints = append(endpoints, chatDiscoveryEndpoints()...)
		endpoints = append(endpoints, sendFileDiscoveryEndpoints()...)

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success":   true,
			"version":   "1.0.0",
			"endpoints": endpoints,
		})
	})

	// Handler for sending messages
	http.HandleFunc("/api/send", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse the request body
		var req SendMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.Recipient == "" {
			http.Error(w, "Recipient is required", http.StatusBadRequest)
			return
		}

		if req.Message == "" && req.MediaPath == "" {
			http.Error(w, "Message or media path is required", http.StatusBadRequest)
			return
		}

		fmt.Println("Received request to send message", req.Message, req.MediaPath)

		// Send the message
		success, message, sent := sendWhatsAppMessage(client, req.Recipient, req.Message, req.MediaPath)
		fmt.Println("Message sent", success, message)
		response := SendMessageResponse{Success: success, Message: message}
		if sent != nil {
			response.ID, response.ChatJID, response.Timestamp = sent.ID, sent.ChatJID, &sent.Timestamp
			if req.MediaPath == "" && client.Store.ID != nil {
				if err := messageStore.storeSentMessage(sent, client.Store.ID.User, req.Message, SentMedia{}); err != nil {
					fmt.Println("Failed to store sent message:", err)
				}
			}
		}
		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Set appropriate status code
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}

		// Send response
		json.NewEncoder(w).Encode(response)
	})

	// Handler for downloading media
	http.HandleFunc("/api/download", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse the request body
		var req DownloadMediaRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.MessageID == "" || req.ChatJID == "" {
			http.Error(w, "Message ID and Chat JID are required", http.StatusBadRequest)
			return
		}

		// Download the media
		success, mediaType, filename, path, err := downloadMedia(client, messageStore, req.MessageID, req.ChatJID)

		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Handle download result
		if !success || err != nil {
			errMsg := "Unknown error"
			if err != nil {
				errMsg = err.Error()
			}

			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(DownloadMediaResponse{
				Success: false,
				Message: fmt.Sprintf("Failed to download media: %s", errMsg),
			})
			return
		}

		// Construct the media URL
		mediaURL := fmt.Sprintf("/api/media/%s/%s", req.ChatJID, filename)

		// Send successful response
		json.NewEncoder(w).Encode(DownloadMediaResponse{
			Success:  true,
			Message:  fmt.Sprintf("Successfully downloaded %s media", mediaType),
			Filename: filename,
			Path:     path,
			MediaURL: mediaURL,
		})
	})

	// Handler for serving media files
	http.HandleFunc("/api/media/", func(w http.ResponseWriter, r *http.Request) {
		// Only allow GET requests
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Extract the path after /api/media/
		// Expected format: /api/media/{chat_jid}/{filename}
		pathParts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/media/"), "/")

		if len(pathParts) < 2 {
			http.Error(w, "Invalid media path. Expected format: /api/media/{chat_jid}/{filename}", http.StatusBadRequest)
			return
		}

		chatJID := pathParts[0]
		filename := strings.Join(pathParts[1:], "/")

		// Validate inputs to prevent directory traversal
		if strings.Contains(chatJID, "..") || strings.Contains(filename, "..") {
			http.Error(w, "Invalid path", http.StatusBadRequest)
			return
		}

		// Construct the file path
		chatDir := fmt.Sprintf("store/%s", strings.ReplaceAll(chatJID, ":", "_"))
		filePath := filepath.Join(chatDir, filename)

		// Get absolute path and verify it's within the store directory
		absPath, err := filepath.Abs(filePath)
		if err != nil {
			http.Error(w, "Invalid file path", http.StatusBadRequest)
			return
		}

		storeDir, err := filepath.Abs("store")
		if err != nil {
			http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}

		// Security check: ensure the resolved path is within the store directory
		if !strings.HasPrefix(absPath, storeDir) {
			http.Error(w, "Access denied", http.StatusForbidden)
			return
		}

		// Check if file exists
		if _, err := os.Stat(filePath); os.IsNotExist(err) {
			http.Error(w, "Media file not found. You may need to download it first using /api/download", http.StatusNotFound)
			return
		}

		// Determine MIME type based on file extension
		ext := strings.ToLower(filepath.Ext(filename))
		mimeType := "application/octet-stream" // default

		switch ext {
		case ".jpg", ".jpeg":
			mimeType = "image/jpeg"
		case ".png":
			mimeType = "image/png"
		case ".gif":
			mimeType = "image/gif"
		case ".webp":
			mimeType = "image/webp"
		case ".mp4":
			mimeType = "video/mp4"
		case ".webm":
			mimeType = "video/webm"
		case ".ogg":
			mimeType = "audio/ogg"
		case ".mp3":
			mimeType = "audio/mpeg"
		case ".opus":
			mimeType = "audio/opus"
		case ".pdf":
			mimeType = "application/pdf"
		case ".doc":
			mimeType = "application/msword"
		case ".docx":
			mimeType = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
		}

		// Set headers
		w.Header().Set("Content-Type", mimeType)
		w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=\"%s\"", filename))

		// Serve the file
		http.ServeFile(w, r, filePath)
	})

	// Handler for listing messages with pagination
	http.HandleFunc("/api/messages", func(w http.ResponseWriter, r *http.Request) {
		// Only allow GET requests
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		filter := parseMessageQueryParams(r)
		messages, total, err := messageStore.GetMessagesWithFilter(filter)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, MessageListResponse{
				Success:  false,
				Messages: []MessageListItem{},
				Pagination: PaginationMetadata{
					Page:       filter.Page,
					Limit:      filter.Limit,
					Total:      0,
					TotalPages: 0,
				},
			})
			return
		}

		totalPages := 0
		if total > 0 {
			totalPages = (total + filter.Limit - 1) / filter.Limit
		}

		writeJSON(w, http.StatusOK, MessageListResponse{
			Success:  true,
			Messages: messages,
			Pagination: PaginationMetadata{
				Page:       filter.Page,
				Limit:      filter.Limit,
				Total:      total,
				TotalPages: totalPages,
			},
		})
	})

	// Handler for getting message details
	http.HandleFunc("/api/message", func(w http.ResponseWriter, r *http.Request) {
		// Only allow GET requests
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse query parameters
		messageID := r.URL.Query().Get("message_id")
		chatJID := r.URL.Query().Get("chat_jid")

		// Validate parameters
		if messageID == "" || chatJID == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(MessageDetailResponse{
				Success: false,
				Message: "message_id and chat_jid are required",
			})
			return
		}

		// Get message details from database
		detail, err := messageStore.GetMessageDetail(messageID, chatJID)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			if err == sql.ErrNoRows {
				w.WriteHeader(http.StatusNotFound)
				json.NewEncoder(w).Encode(MessageDetailResponse{
					Success: false,
					Message: "Message not found",
				})
			} else {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(MessageDetailResponse{
					Success: false,
					Message: fmt.Sprintf("Failed to retrieve message: %v", err),
				})
			}
			return
		}

		// Try to get sender name from contacts
		if !detail.IsFromMe {
			// Parse the sender JID
			if senderJID, err := types.ParseJID(detail.Sender); err == nil {
				if contact, err := client.Store.Contacts.GetContact(context.Background(), senderJID); err == nil && contact.FullName != "" {
					detail.SenderName = contact.FullName
				} else {
					detail.SenderName = detail.Sender
				}
			} else {
				detail.SenderName = detail.Sender
			}
		} else {
			detail.SenderName = "Me"
		}

		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Send successful response
		json.NewEncoder(w).Encode(detail)
	})

	// Handler for listing contacts with pagination, search, and sorting
	http.HandleFunc("/api/contacts", func(w http.ResponseWriter, r *http.Request) {
		// Only allow GET requests
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse query parameters
		pageStr := r.URL.Query().Get("page")
		limitStr := r.URL.Query().Get("limit")
		search := r.URL.Query().Get("search")
		phone := r.URL.Query().Get("phone")
		sortBy := r.URL.Query().Get("sort_by")
		sortOrder := r.URL.Query().Get("sort_order")

		// Default values
		page := 1
		limit := 50

		// Parse page parameter
		if pageStr != "" {
			if p, err := strconv.Atoi(pageStr); err == nil && p > 0 {
				page = p
			}
		}

		// Parse limit parameter
		if limitStr != "" {
			if l, err := strconv.Atoi(limitStr); err == nil && l > 0 && l <= 100 {
				limit = l
			}
		}

		// Default sort parameters
		if sortBy == "" {
			sortBy = "name"
		}
		if sortOrder == "" {
			// Default order depends on sort type
			if sortBy == "name" {
				sortOrder = "asc"
			} else {
				sortOrder = "desc"
			}
		}

		// Get all contacts with stats
		allContacts, err := getAllContactsWithStats(client, messageStore)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(ContactListResponse{
				Success:  false,
				Contacts: []ContactListItem{},
				Pagination: PaginationMetadata{
					Page:       page,
					Limit:      limit,
					Total:      0,
					TotalPages: 0,
				},
			})
			return
		}

		// Apply search filter (searches name, push name, phone)
		filteredContacts := filterContacts(allContacts, search)

		// Apply phone filter (searches only phone number)
		filteredContacts = filterContactsByPhone(filteredContacts, phone)

		// Apply sorting
		sortContacts(filteredContacts, sortBy, sortOrder)

		// Calculate pagination
		total := len(filteredContacts)
		totalPages := (total + limit - 1) / limit

		// Apply pagination
		paginatedContacts := paginateContacts(filteredContacts, page, limit)

		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Send successful response
		json.NewEncoder(w).Encode(ContactListResponse{
			Success:  true,
			Contacts: paginatedContacts,
			Pagination: PaginationMetadata{
				Page:       page,
				Limit:      limit,
				Total:      total,
				TotalPages: totalPages,
			},
		})
	})

	// Handler for getting individual contact details
	http.HandleFunc("/api/contact", func(w http.ResponseWriter, r *http.Request) {
		// Only allow GET requests
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse query parameters
		jidStr := r.URL.Query().Get("jid")

		// Validate parameters
		if jidStr == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(ContactDetailResponse{
				Success: false,
				Message: "jid parameter is required",
			})
			return
		}

		// Parse JID
		jid, err := types.ParseJID(jidStr)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(ContactDetailResponse{
				Success: false,
				Message: fmt.Sprintf("Invalid JID format: %v", err),
			})
			return
		}

		// Get contact from WhatsApp
		contact, err := client.Store.Contacts.GetContact(context.Background(), jid)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(ContactDetailResponse{
				Success: false,
				Message: "Contact not found",
			})
			return
		}

		// Get message stats
		stats, err := messageStore.GetContactMessageStats(jidStr)
		if err != nil {
			// If no stats, use empty stats
			stats = ContactMessageStats{}
		}

		// Build response
		detail := ContactDetailResponse{
			Success:      true,
			JID:          jidStr,
			PhoneNumber:  jid.User,
			FullName:     contact.FullName,
			FirstName:    contact.FirstName,
			PushName:     contact.PushName,
			BusinessName: contact.BusinessName,
			MessageStats: stats,
		}

		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Send successful response
		json.NewEncoder(w).Encode(detail)
	})

	// Handler for triggering history sync
	http.HandleFunc("/api/sync-history", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Defer panic recovery
		defer func() {
			if rec := recover(); rec != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"message": fmt.Sprintf("Panic during history sync: %v", rec),
				})
			}
		}()

		// Request history sync
		err := requestHistorySync(client)

		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		if err != nil {
			// Send error response
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": fmt.Sprintf("Failed to request history sync: %v", err),
			})
			return
		}

		// Send successful response
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": "History sync requested. WhatsApp will send message history in the background. Check logs for progress.",
		})
	})

	// Handler for authentication status API
	http.HandleFunc("/api/auth-whatsapp/status", func(w http.ResponseWriter, r *http.Request) {
		qrCode, authenticated := authState.GetState()
		qrAge := authState.GetQRAge()

		// WhatsApp QR codes typically expire after 60 seconds
		estimatedExpiry := 60

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"authenticated":            authenticated,
			"has_qr_code":              qrCode != "",
			"qr_age_seconds":           qrAge,
			"estimated_expiry_seconds": estimatedExpiry,
		})
	})

	// Handler for QR code image
	http.HandleFunc("/api/auth-whatsapp/qr.png", func(w http.ResponseWriter, r *http.Request) {
		qrCode, authenticated := authState.GetState()

		if authenticated {
			http.Error(w, "Already authenticated", http.StatusGone)
			return
		}

		if qrCode == "" {
			http.Error(w, "No QR code available", http.StatusNotFound)
			return
		}

		// Generate QR code image
		png, err := qrcode.Encode(qrCode, qrcode.Medium, 256)
		if err != nil {
			http.Error(w, "Failed to generate QR code", http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.Write(png)
	})

	// Handler for refreshing QR code (triggers new QR generation)
	http.HandleFunc("/api/auth-whatsapp/refresh", func(w http.ResponseWriter, r *http.Request) {
		_, authenticated := authState.GetState()

		// If already authenticated, no need to refresh
		if authenticated {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success":       true,
				"authenticated": true,
				"message":       "Already authenticated",
			})
			return
		}

		// If not authenticated, disconnect and reconnect to get fresh QR code
		if client.IsConnected() {
			client.Disconnect()
		}

		startQRPairing(client, appLogger)

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": "QR code refresh triggered",
		})
	})

	// Handler for authentication web UI
	http.HandleFunc("/auth-whatsapp", func(w http.ResponseWriter, r *http.Request) {
		html := `<!DOCTYPE html>
<html>
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
    <title>WhatsApp Authentication</title>
    <style>
        * { margin: 0; padding: 0; box-sizing: border-box; }
        body {
            font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, Oxygen, Ubuntu, Cantarell, sans-serif;
            background: linear-gradient(135deg, #667eea 0%, #764ba2 100%);
            min-height: 100vh;
            display: flex;
            align-items: center;
            justify-content: center;
            padding: 20px;
        }
        .container {
            background: white;
            border-radius: 20px;
            padding: 40px;
            box-shadow: 0 20px 60px rgba(0,0,0,0.3);
            text-align: center;
            max-width: 500px;
            width: 100%;
        }
        h1 {
            color: #333;
            margin-bottom: 10px;
            font-size: 28px;
        }
        .subtitle {
            color: #666;
            margin-bottom: 30px;
            font-size: 14px;
        }
        #qr-container {
            margin: 30px 0;
            min-height: 280px;
            display: flex;
            align-items: center;
            justify-content: center;
        }
        #qr-code {
            border-radius: 10px;
            box-shadow: 0 4px 15px rgba(0,0,0,0.1);
        }
        .timer-container {
            margin: 15px 0;
            display: none;
        }
        .timer-text {
            font-size: 16px;
            font-weight: 600;
            color: #667eea;
            margin-bottom: 8px;
        }
        .timer-text.expiring {
            color: #f39c12;
        }
        .timer-text.expired {
            color: #e74c3c;
        }
        .progress-bar {
            width: 100%;
            height: 8px;
            background: #e0e0e0;
            border-radius: 4px;
            overflow: hidden;
        }
        .progress-fill {
            height: 100%;
            background: linear-gradient(90deg, #667eea, #764ba2);
            transition: width 0.3s ease, background 0.3s ease;
            border-radius: 4px;
        }
        .progress-fill.expiring {
            background: linear-gradient(90deg, #f39c12, #e67e22);
        }
        .progress-fill.expired {
            background: linear-gradient(90deg, #e74c3c, #c0392b);
        }
        .status {
            padding: 15px;
            border-radius: 10px;
            margin-top: 20px;
            font-weight: 500;
        }
        .status.waiting {
            background: #fff3cd;
            color: #856404;
        }
        .status.success {
            background: #d4edda;
            color: #155724;
        }
        .status.error {
            background: #f8d7da;
            color: #721c24;
        }
        .status.info {
            background: #d1ecf1;
            color: #0c5460;
        }
        .loading {
            display: inline-block;
            width: 20px;
            height: 20px;
            border: 3px solid #f3f3f3;
            border-top: 3px solid #667eea;
            border-radius: 50%;
            animation: spin 1s linear infinite;
            margin-right: 10px;
        }
        @keyframes spin {
            0% { transform: rotate(0deg); }
            100% { transform: rotate(360deg); }
        }
        .refresh-btn {
            margin-top: 15px;
            padding: 10px 20px;
            background: #667eea;
            color: white;
            border: none;
            border-radius: 8px;
            font-size: 14px;
            font-weight: 600;
            cursor: pointer;
            transition: background 0.3s ease;
            display: none;
        }
        .refresh-btn:hover {
            background: #764ba2;
        }
        .refresh-btn:active {
            transform: scale(0.98);
        }
        .instructions {
            color: #666;
            margin-top: 20px;
            font-size: 14px;
            line-height: 1.6;
        }
        .checkmark {
            font-size: 64px;
            color: #28a745;
            animation: checkmark 0.5s ease-in-out;
        }
        @keyframes checkmark {
            0% { transform: scale(0); }
            50% { transform: scale(1.2); }
            100% { transform: scale(1); }
        }
    </style>
</head>
<body>
    <div class="container">
        <h1>🔐 WhatsApp Authentication</h1>
        <p class="subtitle">Scan the QR code to connect your WhatsApp</p>

        <div id="qr-container">
            <div class="loading"></div>
        </div>

        <div class="timer-container" id="timer-container">
            <div class="timer-text" id="timer-text">QR Code: 60s remaining</div>
            <div class="progress-bar">
                <div class="progress-fill" id="progress-fill" style="width: 100%"></div>
            </div>
        </div>

        <button class="refresh-btn" id="refresh-btn" onclick="manualRefresh()">🔄 Refresh QR Code</button>

        <div id="status" class="status waiting">
            Waiting for QR code...
        </div>

        <div class="instructions">
            <strong>How to scan:</strong><br>
            1. Open WhatsApp on your phone<br>
            2. Go to Settings → Linked Devices<br>
            3. Tap "Link a Device"<br>
            4. Point your camera at the QR code above
        </div>
    </div>

    <script>
        let lastState = null;
        let timerInterval = null;

        function updateTimer(qrAge, expiryTime) {
            const timerContainer = document.getElementById('timer-container');
            const timerText = document.getElementById('timer-text');
            const progressFill = document.getElementById('progress-fill');
            const refreshBtn = document.getElementById('refresh-btn');

            const remaining = Math.max(0, expiryTime - qrAge);
            const percentage = (remaining / expiryTime) * 100;

            // Update timer text
            if (remaining > 0) {
                timerText.textContent = 'QR Code: ' + remaining + 's remaining';
                timerContainer.style.display = 'block';
                refreshBtn.style.display = 'none';
            } else {
                timerText.textContent = 'QR Code expired - Generating new one...';
                timerContainer.style.display = 'block';
                refreshBtn.style.display = 'inline-block';
            }

            // Update progress bar
            progressFill.style.width = percentage + '%';

            // Update colors based on time remaining
            if (remaining <= 0) {
                timerText.className = 'timer-text expired';
                progressFill.className = 'progress-fill expired';
            } else if (remaining <= 15) {
                timerText.className = 'timer-text expiring';
                progressFill.className = 'progress-fill expiring';
            } else {
                timerText.className = 'timer-text';
                progressFill.className = 'progress-fill';
            }
        }

        function startTimer(initialAge, expiryTime) {
            // Clear existing timer
            if (timerInterval) {
                clearInterval(timerInterval);
            }

            let currentAge = initialAge;
            updateTimer(currentAge, expiryTime);

            // Update every second
            timerInterval = setInterval(() => {
                currentAge++;
                updateTimer(currentAge, expiryTime);
            }, 1000);
        }

        function stopTimer() {
            if (timerInterval) {
                clearInterval(timerInterval);
                timerInterval = null;
            }
            document.getElementById('timer-container').style.display = 'none';
            document.getElementById('refresh-btn').style.display = 'none';
        }

        async function manualRefresh() {
            const statusDiv = document.getElementById('status');
            statusDiv.className = 'status info';
            statusDiv.textContent = '🔄 Refreshing QR code...';

            try {
                await fetch('/api/auth-whatsapp/refresh', { method: 'POST' });
                stopTimer();
                setTimeout(checkAuth, 500);
            } catch (error) {
                console.error('Error refreshing QR code:', error);
                statusDiv.className = 'status error';
                statusDiv.textContent = '⚠ Failed to refresh. Retrying...';
                setTimeout(checkAuth, 2000);
            }
        }

        async function checkAuth() {
            try {
                const response = await fetch('/api/auth-whatsapp/status');
                const data = await response.json();

                const statusDiv = document.getElementById('status');
                const qrContainer = document.getElementById('qr-container');

                if (data.authenticated) {
                    if (lastState !== 'authenticated') {
                        stopTimer();
                        qrContainer.innerHTML = '<div class="checkmark">✓</div>';
                        statusDiv.className = 'status success';
                        statusDiv.textContent = '✓ Successfully authenticated!';
                        lastState = 'authenticated';
                    }
                    // Stop checking after authentication
                    return;
                } else if (data.has_qr_code) {
                    const qrAge = data.qr_age_seconds || 0;
                    const expiryTime = data.estimated_expiry_seconds || 60;

                    if (lastState !== 'has_qr') {
                        qrContainer.innerHTML = '<img id="qr-code" src="/api/auth-whatsapp/qr.png?' + Date.now() + '" alt="QR Code">';
                        lastState = 'has_qr';
                    }

                    // Update status message based on QR age
                    if (qrAge >= expiryTime) {
                        statusDiv.className = 'status info';
                        statusDiv.textContent = '⏱️ QR code expired - New one generating...';
                    } else if (qrAge >= expiryTime - 10) {
                        statusDiv.className = 'status waiting';
                        statusDiv.textContent = '⚡ QR code expiring soon - Scan quickly!';
                    } else {
                        statusDiv.className = 'status waiting';
                        statusDiv.textContent = '📱 Scan the QR code with WhatsApp';
                    }

                    // Start/update timer
                    if (!timerInterval) {
                        startTimer(qrAge, expiryTime);
                    }

                    // Refresh QR code image
                    const img = document.getElementById('qr-code');
                    if (img) {
                        img.src = '/api/auth-whatsapp/qr.png?' + Date.now();
                    }
                } else {
                    if (lastState !== 'waiting') {
                        stopTimer();
                        qrContainer.innerHTML = '<div class="loading"></div>';
                        statusDiv.className = 'status waiting';
                        statusDiv.textContent = 'Generating fresh QR code...';
                        lastState = 'waiting';
                    }
                }

                // Check again in 2 seconds
                setTimeout(checkAuth, 2000);
            } catch (error) {
                console.error('Error checking auth status:', error);
                const statusDiv = document.getElementById('status');
                stopTimer();
                statusDiv.className = 'status error';
                statusDiv.textContent = '⚠ Connection error. Retrying...';
                setTimeout(checkAuth, 5000);
            }
        }

        // Trigger QR code refresh on page load
        async function init() {
            try {
                // Call refresh endpoint to get a fresh QR code
                await fetch('/api/auth-whatsapp/refresh', { method: 'POST' });
                // Wait a moment for the QR code to be generated
                setTimeout(checkAuth, 500);
            } catch (error) {
                console.error('Error refreshing QR code:', error);
                // Start checking anyway
                checkAuth();
            }
        }

        // Start initialization
        init();
    </script>
</body>
</html>`
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(html))
	})

	registerWorkGroupHandlers(messageStore)
	registerProfilePictureHandlers(client)
	registerChatHandlers(client, messageStore)
	registerSendFileHandlers(client, messageStore)
	registerHistoryAndMediaHandlers(client, messageStore)

	// Start the server
	serverAddr := fmt.Sprintf(":%d", port)
	fmt.Printf("Starting REST API server on %s...\n", serverAddr)

	// Run server in a goroutine so it doesn't block
	go func() {
		if err := http.ListenAndServe(serverAddr, nil); err != nil {
			fmt.Printf("REST API server error: %v\n", err)
		}
	}()
}

func main() {
	// Set up logger
	logger := waLog.Stdout("Client", "INFO", true)
	appLogger = logger
	logger.Infof("Starting WhatsApp client...")

	// Create database connection for storing session data
	dbLog := waLog.Stdout("Database", "INFO", true)

	// Create directory for database if it doesn't exist
	if err := os.MkdirAll("store", 0755); err != nil {
		logger.Errorf("Failed to create store directory: %v", err)
		return
	}

	container, err := sqlstore.New(context.Background(), "sqlite3", "file:store/whatsapp.db?_foreign_keys=on", dbLog)
	if err != nil {
		logger.Errorf("Failed to connect to database: %v", err)
		return
	}

	// Get device store - This contains session information
	deviceStore, err := container.GetFirstDevice(context.Background())
	if err != nil {
		if err == sql.ErrNoRows {
			// No device exists, create one
			deviceStore = container.NewDevice()
			logger.Infof("Created new device")
		} else {
			logger.Errorf("Failed to get device: %v", err)
			return
		}
	}

	// Create client instance
	client := whatsmeow.NewClient(deviceStore, logger)
	if client == nil {
		logger.Errorf("Failed to create WhatsApp client")
		return
	}

	// Initialize message store
	messageStore, err := NewMessageStore()
	if err != nil {
		logger.Errorf("Failed to initialize message store: %v", err)
		return
	}
	defer messageStore.Close()

	// Start REST API server early so the web UI is available for QR code scanning
	startRESTServer(client, messageStore, 8080)

	// Setup event handling for messages and history sync
	client.AddEventHandler(func(evt interface{}) {
		switch v := evt.(type) {
		case *events.Message:
			// Check if this is a protocol message response
			if v.Message != nil && v.Message.ProtocolMessage != nil {
				protoMsg := v.Message.ProtocolMessage
				fmt.Printf("\n📨 PROTOCOL MESSAGE received from %s\n", v.Info.Sender)
				fmt.Printf("Type: %v\n", protoMsg.GetType())

				// Check for peer data operation response
				if resp := protoMsg.GetPeerDataOperationRequestResponseMessage(); resp != nil {
					fmt.Printf("🔍 PEER DATA OPERATION RESPONSE\n")
					fmt.Printf("Request Type: %v\n", resp.GetPeerDataOperationRequestType())

					// Iterate through results array
					for _, result := range resp.GetPeerDataOperationResult() {
						if fullHistResp := result.GetFullHistorySyncOnDemandRequestResponse(); fullHistResp != nil {
							fmt.Printf("📊 FULL HISTORY SYNC RESPONSE:\n")
							fmt.Printf("  Request ID: %s\n", fullHistResp.GetRequestMetadata().GetRequestID())
							fmt.Printf("  Response Code: %v\n", fullHistResp.GetResponseCode())

							switch fullHistResp.GetResponseCode() {
							case 0:
								fmt.Printf("  ✅ REQUEST_SUCCESS - History sync accepted!\n")
							case 1:
								fmt.Printf("  ⏱️  REQUEST_TIME_EXPIRED\n")
							case 2:
								fmt.Printf("  ❌ DECLINED_SHARING_HISTORY - User/phone declined\n")
							case 3:
								fmt.Printf("  ❌ GENERIC_ERROR\n")
							case 4:
								fmt.Printf("  ❌ ERROR_REQUEST_ON_NON_SMB_PRIMARY - Not a business account\n")
							case 5:
								fmt.Printf("  ❌ ERROR_HOSTED_DEVICE_NOT_CONNECTED - Phone not connected\n")
							case 6:
								fmt.Printf("  ❌ ERROR_HOSTED_DEVICE_LOGIN_TIME_NOT_SET\n")
							}
						}
					}
				}
			}

			// Process regular messages
			handleMessage(client, messageStore, v, logger)

		case *events.HistorySync:
			fmt.Printf("\n🔄 HISTORY SYNC EVENT received!\n")
			fmt.Printf("Conversations: %d\n", len(v.Data.Conversations))
			fmt.Printf("Sync Type: %v\n", v.Data.GetSyncType())
			// Process history sync events
			handleHistorySync(client, messageStore, v, logger)

		case *events.MediaRetry:
			fmt.Printf("🔁 MediaRetry event received for message %s (error=%v)\n", v.MessageID, v.Error)
			defaultMediaRetryHub.Deliver(v)

		case *events.Connected:
			logger.Infof("Connected to WhatsApp")
			authState.SetAuthenticated()

		case *events.LoggedOut:
			logger.Warnf("Device logged out, please scan QR code to log in again")
			authState.SetUnauthenticated()
			go startQRPairing(client, logger)

		case *events.ClientOutdated:
			logger.Warnf("WhatsApp client outdated, please rebuild with latest whatsmeow")
			authState.SetUnauthenticated()
			client.Disconnect()

		default:
			// Log any other events for debugging
			fmt.Printf("📩 Event: %T\n", evt)
		}
	})

	// Create channel to track connection success
	connected := make(chan bool, 1)

	// Connect to WhatsApp
	if client.Store.ID == nil {
		startQRPairing(client, logger)

		select {
		case <-connected:
			fmt.Println("\nSuccessfully connected and authenticated!")
		case <-time.After(3 * time.Minute):
			logger.Warnf("Timeout waiting for QR code scan, REST API remains available for auth")
		}
	} else {
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect with existing session: %v", err)
			startQRPairing(client, logger)
		} else if client.IsConnected() {
			authState.SetAuthenticated()
			connected <- true
		} else {
			logger.Warnf("Existing session did not connect, starting QR pairing")
			startQRPairing(client, logger)
		}
	}

	// Wait a moment for connection to stabilize
	time.Sleep(2 * time.Second)

	if client.IsConnected() {
		fmt.Println("\n✓ Connected to WhatsApp! Type 'help' for commands.")
	} else {
		fmt.Println("\n⚠ Not connected to WhatsApp. Open /auth-whatsapp to scan QR code.")
	}

	// Create a channel to keep the main goroutine alive
	exitChan := make(chan os.Signal, 1)
	signal.Notify(exitChan, syscall.SIGINT, syscall.SIGTERM)

	fmt.Println("REST server is running. Press Ctrl+C to disconnect and exit.")

	// Wait for termination signal
	<-exitChan

	fmt.Println("Disconnecting...")
	// Disconnect client
	client.Disconnect()
}

// GetChatName determines the appropriate name for a chat based on JID and other info
func GetChatName(client *whatsmeow.Client, messageStore *MessageStore, jid types.JID, chatJID string, conversation interface{}, sender string, logger waLog.Logger) string {
	// First, check if chat already exists in database with a name
	var existingName string
	err := messageStore.db.QueryRow("SELECT name FROM chats WHERE jid = ?", chatJID).Scan(&existingName)
	if err == nil && existingName != "" {
		// Chat exists with a name, use that
		logger.Infof("Using existing chat name for %s: %s", chatJID, existingName)
		return existingName
	}

	// Need to determine chat name
	var name string

	if jid.Server == "g.us" {
		// This is a group chat
		logger.Infof("Getting name for group: %s", chatJID)

		// Use conversation data if provided (from history sync)
		if conversation != nil {
			// Extract name from conversation if available
			// This uses type assertions to handle different possible types
			var displayName, convName *string
			// Try to extract the fields we care about regardless of the exact type
			v := reflect.ValueOf(conversation)
			if v.Kind() == reflect.Ptr && !v.IsNil() {
				v = v.Elem()

				// Try to find DisplayName field
				if displayNameField := v.FieldByName("DisplayName"); displayNameField.IsValid() && displayNameField.Kind() == reflect.Ptr && !displayNameField.IsNil() {
					dn := displayNameField.Elem().String()
					displayName = &dn
				}

				// Try to find Name field
				if nameField := v.FieldByName("Name"); nameField.IsValid() && nameField.Kind() == reflect.Ptr && !nameField.IsNil() {
					n := nameField.Elem().String()
					convName = &n
				}
			}

			// Use the name we found
			if displayName != nil && *displayName != "" {
				name = *displayName
			} else if convName != nil && *convName != "" {
				name = *convName
			}
		}

		// If we didn't get a name, try group info
		if name == "" {
			groupInfo, err := client.GetGroupInfo(context.Background(), jid)
			if err == nil && groupInfo.Name != "" {
				name = groupInfo.Name
			} else {
				// Fallback name for groups
				name = fmt.Sprintf("Group %s", jid.User)
			}
		}

		logger.Infof("Using group name: %s", name)
	} else {
		// This is an individual contact
		logger.Infof("Getting name for contact: %s", chatJID)

		// Just use contact info (full name)
		contact, err := client.Store.Contacts.GetContact(context.Background(), jid)
		if err == nil && contact.FullName != "" {
			name = contact.FullName
		} else if sender != "" {
			// Fallback to sender
			name = sender
		} else {
			// Last fallback to JID
			name = jid.User
		}

		logger.Infof("Using contact name: %s", name)
	}

	return name
}

// Handle history sync events
func handleHistorySync(client *whatsmeow.Client, messageStore *MessageStore, historySync *events.HistorySync, logger waLog.Logger) {
	fmt.Printf("Received history sync event with %d conversations\n", len(historySync.Data.Conversations))

	syncedCount := 0
	for _, conversation := range historySync.Data.Conversations {
		// Parse JID from the conversation
		if conversation.ID == nil {
			continue
		}

		chatJID := *conversation.ID

		// Try to parse the JID
		jid, err := types.ParseJID(chatJID)
		if err != nil {
			logger.Warnf("Failed to parse JID %s: %v", chatJID, err)
			continue
		}

		// Get appropriate chat name by passing the history sync conversation directly
		name := GetChatName(client, messageStore, jid, chatJID, conversation, "", logger)

		// Process messages
		messages := conversation.Messages
		fmt.Printf("History sync conversation %s (%s): %d messages (end_of_history=%v, end_type=%v, unread=%d)\n",
			chatJID, name, len(messages), conversation.GetEndOfHistoryTransfer(), conversation.GetEndOfHistoryTransferType(), conversation.GetUnreadCount())
		if len(messages) > 0 {
			// Update chat with latest message timestamp
			latestMsg := messages[0]
			if latestMsg == nil || latestMsg.Message == nil {
				continue
			}

			// Get timestamp from message info
			timestamp := time.Time{}
			if ts := latestMsg.Message.GetMessageTimestamp(); ts != 0 {
				timestamp = time.Unix(int64(ts), 0)
			} else {
				continue
			}

			messageStore.StoreChat(chatJID, name, timestamp)

			// Store messages
			for _, msg := range messages {
				if msg == nil || msg.Message == nil {
					continue
				}

				// Extract text content
				var content string
				if msg.Message.Message != nil {
					if conv := msg.Message.Message.GetConversation(); conv != "" {
						content = conv
					} else if ext := msg.Message.Message.GetExtendedTextMessage(); ext != nil {
						content = ext.GetText()
					}
				}

				// Extract media info
				var mediaType, filename, url string
				var mediaKey, fileSHA256, fileEncSHA256 []byte
				var fileLength uint64

				if msg.Message.Message != nil {
					mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength = extractMediaInfo(msg.Message.Message)
				}

				// Log the message content for debugging
				logger.Infof("Message content: %v, Media Type: %v", content, mediaType)

				// Skip messages with no content and no media
				if content == "" && mediaType == "" {
					continue
				}

				// Determine sender
				var sender string
				isFromMe := false
				if msg.Message.Key != nil {
					if msg.Message.Key.FromMe != nil {
						isFromMe = *msg.Message.Key.FromMe
					}
					if !isFromMe && msg.Message.Key.Participant != nil && *msg.Message.Key.Participant != "" {
						sender = *msg.Message.Key.Participant
					} else if isFromMe {
						sender = client.Store.ID.User
					} else {
						sender = jid.User
					}
				} else {
					sender = jid.User
				}

				// Store message
				msgID := ""
				if msg.Message.Key != nil && msg.Message.Key.ID != nil {
					msgID = *msg.Message.Key.ID
				}

				// Get message timestamp
				timestamp := time.Time{}
				if ts := msg.Message.GetMessageTimestamp(); ts != 0 {
					timestamp = time.Unix(int64(ts), 0)
				} else {
					continue
				}

				err = messageStore.StoreMessage(
					msgID,
					chatJID,
					sender,
					content,
					timestamp,
					isFromMe,
					mediaType,
					filename,
					url,
					mediaKey,
					fileSHA256,
					fileEncSHA256,
					fileLength,
				)
				if err != nil {
					logger.Warnf("Failed to store history message: %v", err)
				} else {
					syncedCount++
					// Log successful message storage
					if mediaType != "" {
						logger.Infof("Stored message: [%s] %s -> %s: [%s: %s] %s",
							timestamp.Format("2006-01-02 15:04:05"), sender, chatJID, mediaType, filename, content)
					} else {
						logger.Infof("Stored message: [%s] %s -> %s: %s",
							timestamp.Format("2006-01-02 15:04:05"), sender, chatJID, content)
					}
				}
			}
		}
	}

	fmt.Printf("History sync complete. Stored %d messages.\n", syncedCount)
}

// BuildFullHistorySyncRequest creates a full history sync request message
func BuildFullHistorySyncRequest() *waE2E.Message {
	// Generate a unique request ID
	requestID := uuid.New().String()

	// Create history sync config with generous limits
	historySyncConfig := &waCompanionReg.DeviceProps_HistorySyncConfig{
		FullSyncDaysLimit:     proto.Uint32(365),    // Sync last 365 days (1 year)
		FullSyncSizeMbLimit:   proto.Uint32(10000),  // Max 10000MB (10GB)
		StorageQuotaMb:        proto.Uint32(10000),  // Storage quota 10GB
		RecentSyncDaysLimit:   proto.Uint32(90),     // Recent sync: 90 days
		SupportCallLogHistory: proto.Bool(true),
		SupportBotUserAgentChatHistory: proto.Bool(true),
		SupportCagReactionsAndPolls: proto.Bool(true),
		SupportBizHostedMsg: proto.Bool(true),
		SupportHostedGroupMsg: proto.Bool(true),
		SupportMessageAssociation: proto.Bool(true),
		SupportGroupHistory: proto.Bool(true),
	}

	// Build the full history sync request
	return &waE2E.Message{
		ProtocolMessage: &waE2E.ProtocolMessage{
			Type: waE2E.ProtocolMessage_PEER_DATA_OPERATION_REQUEST_MESSAGE.Enum(),
			PeerDataOperationRequestMessage: &waE2E.PeerDataOperationRequestMessage{
				PeerDataOperationRequestType: waE2E.PeerDataOperationRequestType_FULL_HISTORY_SYNC_ON_DEMAND.Enum(),
				FullHistorySyncOnDemandRequest: &waE2E.PeerDataOperationRequestMessage_FullHistorySyncOnDemandRequest{
					RequestMetadata: &waE2E.FullHistorySyncOnDemandRequestMetadata{
						RequestID: proto.String(requestID),
					},
					HistorySyncConfig: historySyncConfig,
				},
			},
		},
	}
}

// Request history sync from the server
func requestHistorySync(client *whatsmeow.Client) error {
	fmt.Printf("requestHistorySync called with client: %p\n", client)

	if client == nil {
		return fmt.Errorf("client is not initialized")
	}

	fmt.Printf("Client is non-nil, checking connection status...\n")

	if !client.IsConnected() {
		return fmt.Errorf("client is not connected to WhatsApp")
	}

	fmt.Printf("Client is connected, checking store ID...\n")

	if client.Store.ID == nil {
		return fmt.Errorf("client is not logged in")
	}

	fmt.Printf("Building full history sync request...\n")

	// Build a full history sync request (not partial)
	historyMsg := BuildFullHistorySyncRequest()
	requestID := historyMsg.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetFullHistorySyncOnDemandRequest().GetRequestMetadata().GetRequestID()

	// Send to our own JID (primary device/phone)
	ownJID := client.Store.ID.ToNonAD()

	fmt.Printf("=== HISTORY SYNC DEBUG ===\n")
	fmt.Printf("Request ID: %s\n", requestID)
	fmt.Printf("Sending to: %s (own JID)\n", ownJID.String())
	fmt.Printf("Store ID: %s\n", client.Store.ID.String())
	fmt.Printf("Request Type: FULL_HISTORY_SYNC_ON_DEMAND\n")
	fmt.Printf("Days Limit: 365 days\n")
	fmt.Printf("Size Limit: 10000 MB\n")
	fmt.Printf("========================\n")

	_, err := client.SendMessage(context.Background(), ownJID, historyMsg)

	if err != nil {
		fmt.Printf("ERROR sending history sync: %v\n", err)
		return fmt.Errorf("failed to send history sync request: %v", err)
	}

	fmt.Printf("✓ History sync request sent successfully at %s\n", time.Now().Format("15:04:05"))
	fmt.Printf("⏳ Waiting for phone to respond with history...\n")
	fmt.Printf("💡 Check your phone for WhatsApp notifications\n")
	return nil
}

// analyzeOggOpus tries to extract duration and generate a simple waveform from an Ogg Opus file
func analyzeOggOpus(data []byte) (duration uint32, waveform []byte, err error) {
	// Try to detect if this is a valid Ogg file by checking for the "OggS" signature
	// at the beginning of the file
	if len(data) < 4 || string(data[0:4]) != "OggS" {
		return 0, nil, fmt.Errorf("not a valid Ogg file (missing OggS signature)")
	}

	// Parse Ogg pages to find the last page with a valid granule position
	var lastGranule uint64
	var sampleRate uint32 = 48000 // Default Opus sample rate
	var preSkip uint16 = 0
	var foundOpusHead bool

	// Scan through the file looking for Ogg pages
	for i := 0; i < len(data); {
		// Check if we have enough data to read Ogg page header
		if i+27 >= len(data) {
			break
		}

		// Verify Ogg page signature
		if string(data[i:i+4]) != "OggS" {
			// Skip until next potential page
			i++
			continue
		}

		// Extract header fields
		granulePos := binary.LittleEndian.Uint64(data[i+6 : i+14])
		pageSeqNum := binary.LittleEndian.Uint32(data[i+18 : i+22])
		numSegments := int(data[i+26])

		// Extract segment table
		if i+27+numSegments >= len(data) {
			break
		}
		segmentTable := data[i+27 : i+27+numSegments]

		// Calculate page size
		pageSize := 27 + numSegments
		for _, segLen := range segmentTable {
			pageSize += int(segLen)
		}

		// Check if we're looking at an OpusHead packet (should be in first few pages)
		if !foundOpusHead && pageSeqNum <= 1 {
			// Look for "OpusHead" marker in this page
			pageData := data[i : i+pageSize]
			headPos := bytes.Index(pageData, []byte("OpusHead"))
			if headPos >= 0 && headPos+12 < len(pageData) {
				// Found OpusHead, extract sample rate and pre-skip
				// OpusHead format: Magic(8) + Version(1) + Channels(1) + PreSkip(2) + SampleRate(4) + ...
				headPos += 8 // Skip "OpusHead" marker
				// PreSkip is 2 bytes at offset 10
				if headPos+12 <= len(pageData) {
					preSkip = binary.LittleEndian.Uint16(pageData[headPos+10 : headPos+12])
					sampleRate = binary.LittleEndian.Uint32(pageData[headPos+12 : headPos+16])
					foundOpusHead = true
					fmt.Printf("Found OpusHead: sampleRate=%d, preSkip=%d\n", sampleRate, preSkip)
				}
			}
		}

		// Keep track of last valid granule position
		if granulePos != 0 {
			lastGranule = granulePos
		}

		// Move to next page
		i += pageSize
	}

	if !foundOpusHead {
		fmt.Println("Warning: OpusHead not found, using default values")
	}

	// Calculate duration based on granule position
	if lastGranule > 0 {
		// Formula for duration: (lastGranule - preSkip) / sampleRate
		durationSeconds := float64(lastGranule-uint64(preSkip)) / float64(sampleRate)
		duration = uint32(math.Ceil(durationSeconds))
		fmt.Printf("Calculated Opus duration from granule: %f seconds (lastGranule=%d)\n",
			durationSeconds, lastGranule)
	} else {
		// Fallback to rough estimation if granule position not found
		fmt.Println("Warning: No valid granule position found, using estimation")
		durationEstimate := float64(len(data)) / 2000.0 // Very rough approximation
		duration = uint32(durationEstimate)
	}

	// Make sure we have a reasonable duration (at least 1 second, at most 300 seconds)
	if duration < 1 {
		duration = 1
	} else if duration > 300 {
		duration = 300
	}

	// Generate waveform
	waveform = placeholderWaveform(duration)

	fmt.Printf("Ogg Opus analysis: size=%d bytes, calculated duration=%d sec, waveform=%d bytes\n",
		len(data), duration, len(waveform))

	return duration, waveform, nil
}

// min returns the smaller of x or y
func min(x, y int) int {
	if x < y {
		return x
	}
	return y
}

// placeholderWaveform generates a synthetic waveform for WhatsApp voice messages
// that appears natural with some variability based on the duration
func placeholderWaveform(duration uint32) []byte {
	// WhatsApp expects a 64-byte waveform for voice messages
	const waveformLength = 64
	waveform := make([]byte, waveformLength)

	// Seed the random number generator for consistent results with the same duration
	rand.Seed(int64(duration))

	// Create a more natural looking waveform with some patterns and variability
	// rather than completely random values

	// Base amplitude and frequency - longer messages get faster frequency
	baseAmplitude := 35.0
	frequencyFactor := float64(min(int(duration), 120)) / 30.0

	for i := range waveform {
		// Position in the waveform (normalized 0-1)
		pos := float64(i) / float64(waveformLength)

		// Create a wave pattern with some randomness
		// Use multiple sine waves of different frequencies for more natural look
		val := baseAmplitude * math.Sin(pos*math.Pi*frequencyFactor*8)
		val += (baseAmplitude / 2) * math.Sin(pos*math.Pi*frequencyFactor*16)

		// Add some randomness to make it look more natural
		val += (rand.Float64() - 0.5) * 15

		// Add some fade-in and fade-out effects
		fadeInOut := math.Sin(pos * math.Pi)
		val = val * (0.7 + 0.3*fadeInOut)

		// Center around 50 (typical voice baseline)
		val = val + 50

		// Ensure values stay within WhatsApp's expected range (0-100)
		if val < 0 {
			val = 0
		} else if val > 100 {
			val = 100
		}

		waveform[i] = byte(val)
	}

	return waveform
}
