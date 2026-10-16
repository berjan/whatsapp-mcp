package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// Largest photo WhatsApp takes as a photo.
const maxImageBytes = 16 << 20

func parseRecipient(recipient string) (types.JID, error) {
	if strings.Contains(recipient, "@") {
		return types.ParseJID(recipient)
	}
	return types.NewJID(recipient, types.DefaultUserServer), nil
}

// sendImage uploads a photo and sends it with a caption. thumbnail is a small JPEG the
// phone shows before it downloads the photo; width and height are the photo's size.
func sendImage(client *whatsmeow.Client, messageStore *MessageStore, recipient, caption, mimeType string,
	data, thumbnail []byte, width, height uint32, filename string) (*SentMessage, error) {
	if !client.IsConnected() {
		return nil, fmt.Errorf("not connected to WhatsApp")
	}
	jid, err := parseRecipient(recipient)
	if err != nil {
		return nil, fmt.Errorf("invalid recipient: %v", err)
	}
	upload, err := client.Upload(context.Background(), data, whatsmeow.MediaImage)
	if err != nil {
		return nil, fmt.Errorf("upload failed: %v", err)
	}
	image := &waProto.ImageMessage{
		Mimetype:      proto.String(mimeType),
		URL:           proto.String(upload.URL),
		DirectPath:    proto.String(upload.DirectPath),
		MediaKey:      upload.MediaKey,
		FileEncSHA256: upload.FileEncSHA256,
		FileSHA256:    upload.FileSHA256,
		FileLength:    proto.Uint64(upload.FileLength),
	}
	if caption != "" {
		image.Caption = proto.String(caption)
	}
	if len(thumbnail) > 0 {
		image.JPEGThumbnail = thumbnail
	}
	if width > 0 && height > 0 {
		image.Width, image.Height = proto.Uint32(width), proto.Uint32(height)
	}
	resp, err := client.SendMessage(context.Background(), jid, &waProto.Message{ImageMessage: image})
	if err != nil {
		return nil, fmt.Errorf("send failed: %v", err)
	}
	sent := &SentMessage{ID: resp.ID, ChatJID: jid.String(), Timestamp: resp.Timestamp}

	if client.Store.ID != nil {
		media := SentMedia{Type: "image", Filename: filename, URL: upload.URL, MediaKey: upload.MediaKey,
			FileSHA256: upload.FileSHA256, FileEncSHA256: upload.FileEncSHA256, FileLength: upload.FileLength}
		if err := messageStore.storeSentMessage(sent, client.Store.ID.User, caption, media); err != nil {
			fmt.Println("Failed to store sent photo:", err)
		}
	}
	return sent, nil
}

func registerSendFileHandlers(client *whatsmeow.Client, messageStore *MessageStore) {
	// POST /api/send-file (multipart): recipient, file, optional caption, thumbnail (small
	// JPEG), width and height. For now only photos (image/jpeg, image/png, image/webp).
	http.HandleFunc("/api/send-file", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, SendMessageResponse{Message: "Method not allowed"})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxImageBytes+(1<<20))
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			writeJSON(w, http.StatusBadRequest, SendMessageResponse{Message: fmt.Sprintf("Invalid form (too big?): %v", err)})
			return
		}
		recipient := strings.TrimSpace(r.FormValue("recipient"))
		if recipient == "" {
			writeJSON(w, http.StatusBadRequest, SendMessageResponse{Message: "recipient is required"})
			return
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			writeJSON(w, http.StatusBadRequest, SendMessageResponse{Message: "file is required"})
			return
		}
		defer file.Close()
		data, err := io.ReadAll(file)
		if err != nil || len(data) == 0 {
			writeJSON(w, http.StatusBadRequest, SendMessageResponse{Message: "file could not be read"})
			return
		}
		mimeType := http.DetectContentType(data)
		switch mimeType {
		case "image/jpeg", "image/png", "image/webp":
		default:
			writeJSON(w, http.StatusBadRequest, SendMessageResponse{Message: "only photos (JPEG, PNG, WebP) for now, not " + mimeType})
			return
		}
		var thumbnail []byte
		if thumb, _, err := r.FormFile("thumbnail"); err == nil {
			thumbnail, _ = io.ReadAll(io.LimitReader(thumb, 256<<10))
			thumb.Close()
		}
		width, _ := strconv.ParseUint(r.FormValue("width"), 10, 32)
		height, _ := strconv.ParseUint(r.FormValue("height"), 10, 32)

		fmt.Println("Received request to send a photo", header.Filename, len(data))
		sent, err := sendImage(client, messageStore, recipient, r.FormValue("caption"), mimeType, data, thumbnail,
			uint32(width), uint32(height), header.Filename)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, SendMessageResponse{Message: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, SendMessageResponse{Success: true, Message: "Photo sent to " + recipient,
			ID: sent.ID, ChatJID: sent.ChatJID, Timestamp: &sent.Timestamp})
	})
}

func sendFileDiscoveryEndpoints() []APIEndpoint {
	return []APIEndpoint{
		{
			Path:        "/api/send-file",
			Method:      "POST",
			Description: "Send a photo uploaded as multipart form data (for now only photos)",
			Parameters: map[string]string{
				"recipient": "Phone number with country code or JID (required)",
				"file":      "The photo: JPEG, PNG or WebP, at most 16 MB (required)",
				"caption":   "Text under the photo (optional)",
				"thumbnail": "Small JPEG shown before the photo is downloaded (optional)",
				"width":     "Width of the photo in pixels (optional)",
				"height":    "Height of the photo in pixels (optional)",
			},
		},
	}
}
