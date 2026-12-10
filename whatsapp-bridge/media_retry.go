package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

type mediaRetryHub struct {
	mu      sync.Mutex
	waiters map[types.MessageID]chan *events.MediaRetry
}

var defaultMediaRetryHub = &mediaRetryHub{
	waiters: make(map[types.MessageID]chan *events.MediaRetry),
}

func (h *mediaRetryHub) register(id types.MessageID) chan *events.MediaRetry {
	ch := make(chan *events.MediaRetry, 1)
	h.mu.Lock()
	h.waiters[id] = ch
	h.mu.Unlock()
	return ch
}

func (h *mediaRetryHub) unregister(id types.MessageID, ch chan *events.MediaRetry) {
	h.mu.Lock()
	if current, ok := h.waiters[id]; ok && current == ch {
		delete(h.waiters, id)
	}
	h.mu.Unlock()
}

func (h *mediaRetryHub) Deliver(evt *events.MediaRetry) {
	if evt == nil {
		return
	}
	h.mu.Lock()
	ch, ok := h.waiters[evt.MessageID]
	if ok {
		delete(h.waiters, evt.MessageID)
	}
	h.mu.Unlock()
	if ok {
		select {
		case ch <- evt:
		default:
		}
	}
}

func isExpiredMediaError(err error) bool {
	return errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410)
}

func appendUniqueJID(list []types.JID, jid types.JID) []types.JID {
	if jid.IsEmpty() {
		return list
	}
	jid = jid.ToNonAD()
	for _, existing := range list {
		if existing == jid {
			return list
		}
	}
	return append(list, jid)
}

func resolveSenderCandidates(ctx context.Context, client *whatsmeow.Client, sender string, isFromMe bool) []types.JID {
	var candidates []types.JID
	if isFromMe {
		if client.Store != nil {
			if client.Store.ID != nil {
				candidates = appendUniqueJID(candidates, *client.Store.ID)
			}
			if !client.Store.LID.IsEmpty() {
				candidates = appendUniqueJID(candidates, client.Store.LID)
			}
		}
		return candidates
	}

	if strings.Contains(sender, "@") {
		if j, err := types.ParseJID(sender); err == nil {
			j = j.ToNonAD()
			candidates = appendUniqueJID(candidates, j)
			if client.Store != nil && client.Store.LIDs != nil {
				switch j.Server {
				case types.HiddenUserServer:
					if pn, err := client.Store.LIDs.GetPNForLID(ctx, j); err == nil && !pn.IsEmpty() {
						candidates = appendUniqueJID(candidates, pn)
					}
				case types.DefaultUserServer:
					if lid, err := client.Store.LIDs.GetLIDForPN(ctx, j); err == nil && !lid.IsEmpty() {
						candidates = appendUniqueJID(candidates, lid)
					}
				}
			}
		}
		return candidates
	}

	if sender == "" {
		return candidates
	}

	lidGuess := types.NewJID(sender, types.HiddenUserServer)
	pnGuess := types.NewJID(sender, types.DefaultUserServer)

	if client.Store != nil && client.Store.LIDs != nil {
		if pn, err := client.Store.LIDs.GetPNForLID(ctx, lidGuess); err == nil && !pn.IsEmpty() {
			candidates = appendUniqueJID(candidates, lidGuess)
			candidates = appendUniqueJID(candidates, pn)
			return candidates
		}
		if lid, err := client.Store.LIDs.GetLIDForPN(ctx, pnGuess); err == nil && !lid.IsEmpty() {
			candidates = appendUniqueJID(candidates, pnGuess)
			candidates = appendUniqueJID(candidates, lid)
			return candidates
		}
	}

	candidates = appendUniqueJID(candidates, pnGuess)
	candidates = appendUniqueJID(candidates, lidGuess)
	return candidates
}

func downloadWithMediaRetry(
	ctx context.Context,
	client *whatsmeow.Client,
	messageStore *MessageStore,
	messageID, chatJID string,
	downloader *MediaDownloader,
) ([]byte, error) {
	mediaData, err := client.Download(ctx, downloader)
	if err == nil || !isExpiredMediaError(err) {
		return mediaData, err
	}

	var sender string
	var isFromMe bool
	if qErr := messageStore.db.QueryRow(
		"SELECT COALESCE(sender, ''), COALESCE(is_from_me, 0) FROM messages WHERE id = ? AND chat_jid = ?",
		messageID, chatJID,
	).Scan(&sender, &isFromMe); qErr != nil {
		return nil, fmt.Errorf("%w (media retry lookup failed: %v)", err, qErr)
	}

	chat, parseErr := types.ParseJID(chatJID)
	if parseErr != nil {
		return nil, fmt.Errorf("%w (invalid chat jid: %v)", err, parseErr)
	}
	isGroup := chat.Server == types.GroupServer

	var senderCandidates []types.JID
	if isGroup {
		senderCandidates = resolveSenderCandidates(ctx, client, sender, isFromMe)
	}
	if len(senderCandidates) == 0 {
		senderCandidates = []types.JID{chat}
	}

	var lastErr error = err
	for _, candidateSender := range senderCandidates {
		msgInfo := &types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     chat,
				Sender:   candidateSender,
				IsFromMe: isFromMe,
				IsGroup:  isGroup,
			},
			ID: types.MessageID(messageID),
		}

		ch := defaultMediaRetryHub.register(msgInfo.ID)
		sendErr := client.SendMediaRetryReceipt(ctx, msgInfo, downloader.MediaKey)
		if sendErr != nil {
			defaultMediaRetryHub.unregister(msgInfo.ID, ch)
			lastErr = fmt.Errorf("send media retry receipt failed: %w", sendErr)
			continue
		}

		fmt.Printf("Requested media retry from phone for message %s (chat=%s sender=%s from_me=%v)\n",
			messageID, chatJID, candidateSender.String(), isFromMe)

		var evt *events.MediaRetry
		select {
		case evt = <-ch:
		case <-time.After(15 * time.Second):
			defaultMediaRetryHub.unregister(msgInfo.ID, ch)
			lastErr = fmt.Errorf("timed out waiting for media retry response from phone (sender=%s)", candidateSender.String())
			continue
		case <-ctx.Done():
			defaultMediaRetryHub.unregister(msgInfo.ID, ch)
			return nil, ctx.Err()
		}

		retryData, decErr := whatsmeow.DecryptMediaRetryNotification(evt, downloader.MediaKey)
		if decErr != nil {
			fmt.Printf("Media retry decrypt/error for %s (sender=%s): %v\n", messageID, candidateSender.String(), decErr)
			lastErr = fmt.Errorf("media retry error (sender=%s): %w", candidateSender.String(), decErr)
			continue
		}
		if retryData.GetResult() != waMmsRetry.MediaRetryNotification_SUCCESS || retryData.GetDirectPath() == "" {
			fmt.Printf("Media retry non-success for %s (sender=%s): result=%s directPath=%q\n",
				messageID, candidateSender.String(), retryData.GetResult().String(), retryData.GetDirectPath())
			lastErr = fmt.Errorf("media retry result %s (sender=%s)", retryData.GetResult().String(), candidateSender.String())
			continue
		}

		newDirectPath := retryData.GetDirectPath()
		newURL := "https://mmg.whatsapp.net" + newDirectPath
		_, _ = messageStore.db.Exec(
			"UPDATE messages SET url = ? WHERE id = ? AND chat_jid = ?",
			newURL, messageID, chatJID,
		)

		retryDownloader := *downloader
		retryDownloader.URL = newURL
		retryDownloader.DirectPath = newDirectPath
		mediaData, dlErr := client.Download(ctx, &retryDownloader)
		if dlErr == nil {
			return mediaData, nil
		}
		lastErr = fmt.Errorf("download after media retry failed: %w", dlErr)
	}

	return nil, lastErr
}

type SyncChatHistoryRequest struct {
	ChatJID           string `json:"chat_jid"`
	Count             int    `json:"count,omitempty"`
	MessageID         string `json:"message_id,omitempty"`
	UseMilliseconds   *bool  `json:"use_ms,omitempty"`
	IncludeAccountLID bool   `json:"include_account_lid,omitempty"`
	SupportInline     bool   `json:"support_inline,omitempty"`
}

type SyncFullHistoryRequest struct {
	DaysLimit   uint32 `json:"days_limit,omitempty"`
	SizeMbLimit uint32 `json:"size_mb_limit,omitempty"`
}

func registerHistoryAndMediaHandlers(client *whatsmeow.Client, messageStore *MessageStore) {
	http.HandleFunc("/api/sync-full-history", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req SyncFullHistoryRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.DaysLimit == 0 {
			req.DaysLimit = 3650
		}
		if req.SizeMbLimit == 0 {
			req.SizeMbLimit = 10000
		}
		requestID := uuid.New().String()
		historyMsg := &waE2E.Message{
			ProtocolMessage: &waE2E.ProtocolMessage{
				Type: waE2E.ProtocolMessage_PEER_DATA_OPERATION_REQUEST_MESSAGE.Enum(),
				PeerDataOperationRequestMessage: &waE2E.PeerDataOperationRequestMessage{
					PeerDataOperationRequestType: waE2E.PeerDataOperationRequestType_FULL_HISTORY_SYNC_ON_DEMAND.Enum(),
					FullHistorySyncOnDemandRequest: &waE2E.PeerDataOperationRequestMessage_FullHistorySyncOnDemandRequest{
						RequestMetadata: &waE2E.FullHistorySyncOnDemandRequestMetadata{
							RequestID: proto.String(requestID),
						},
						HistorySyncConfig: &waCompanionReg.DeviceProps_HistorySyncConfig{
							FullSyncDaysLimit:              proto.Uint32(req.DaysLimit),
							FullSyncSizeMbLimit:            proto.Uint32(req.SizeMbLimit),
							StorageQuotaMb:                 proto.Uint32(req.SizeMbLimit),
							RecentSyncDaysLimit:            proto.Uint32(365),
							SupportCallLogHistory:          proto.Bool(true),
							SupportBotUserAgentChatHistory: proto.Bool(true),
							SupportCagReactionsAndPolls:    proto.Bool(true),
							SupportBizHostedMsg:            proto.Bool(true),
							SupportHostedGroupMsg:          proto.Bool(true),
							SupportMessageAssociation:      proto.Bool(true),
							SupportGroupHistory:            proto.Bool(true),
						},
					},
				},
			},
		}
		resp, err := client.SendPeerMessage(r.Context(), historyMsg)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]interface{}{
				"success": false,
				"message": fmt.Sprintf("SendPeerMessage failed: %v", err),
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"success":    true,
			"request_id": requestID,
			"resp_id":    resp.ID,
			"days_limit": req.DaysLimit,
		})
	})

	http.HandleFunc("/api/sync-chat-history", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req SyncChatHistoryRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ChatJID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{
				"success": false,
				"message": "chat_jid is required",
			})
			return
		}
		if req.Count <= 0 {
			req.Count = 50
		}
		if req.Count > 500 {
			req.Count = 500
		}

		chat, err := types.ParseJID(req.ChatJID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{
				"success": false,
				"message": fmt.Sprintf("invalid chat_jid: %v", err),
			})
			return
		}

		var oldestID, sender, tsStr string
		var isFromMe bool
		var totalCount int
		if err := messageStore.db.QueryRow(
			"SELECT COUNT(*) FROM messages WHERE chat_jid = ?",
			req.ChatJID,
		).Scan(&totalCount); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]interface{}{
				"success": false,
				"message": fmt.Sprintf("failed to count messages: %v", err),
			})
			return
		}

		if req.MessageID != "" {
			err = messageStore.db.QueryRow(
				"SELECT id, COALESCE(sender, ''), COALESCE(is_from_me, 0), timestamp FROM messages WHERE chat_jid = ? AND id = ?",
				req.ChatJID, req.MessageID,
			).Scan(&oldestID, &sender, &isFromMe, &tsStr)
		} else {
			err = messageStore.db.QueryRow(
				"SELECT id, COALESCE(sender, ''), COALESCE(is_from_me, 0), timestamp FROM messages WHERE chat_jid = ? ORDER BY timestamp ASC LIMIT 1",
				req.ChatJID,
			).Scan(&oldestID, &sender, &isFromMe, &tsStr)
		}
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]interface{}{
				"success": false,
				"message": fmt.Sprintf("message not found for chat %s: %v", req.ChatJID, err),
			})
			return
		}

		ts := parseStoredTime(tsStr)
		if ts == nil {
			writeJSON(w, http.StatusInternalServerError, map[string]interface{}{
				"success": false,
				"message": fmt.Sprintf("failed to parse oldest timestamp %q", tsStr),
			})
			return
		}

		senderJID := chat
		if chat.Server == types.GroupServer {
			if candidates := resolveSenderCandidates(r.Context(), client, sender, isFromMe); len(candidates) > 0 {
				senderJID = candidates[0]
			}
		}

		oldestInfo := &types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     chat,
				Sender:   senderJID,
				IsFromMe: isFromMe,
				IsGroup:  chat.Server == types.GroupServer,
			},
			ID:        types.MessageID(oldestID),
			Timestamp: *ts,
		}

		historyReq := client.BuildHistorySyncRequest(oldestInfo, req.Count)
		useMs := true
		if req.UseMilliseconds != nil {
			useMs = *req.UseMilliseconds
		}
		if pm := historyReq.GetProtocolMessage(); pm != nil {
			if pdor := pm.GetPeerDataOperationRequestMessage(); pdor != nil {
				if od := pdor.GetHistorySyncOnDemandRequest(); od != nil {
					if useMs {
						od.OldestMsgTimestampMS = proto.Int64(ts.UnixMilli())
					} else {
						od.OldestMsgTimestampMS = proto.Int64(ts.Unix())
					}
					if req.IncludeAccountLID && client.Store != nil && !client.Store.LID.IsEmpty() {
						od.AccountLid = proto.String(client.Store.LID.ToNonAD().String())
					}
					if req.SupportInline {
						od.SupportInlineResponse = proto.Bool(true)
					}
				}
			}
		}
		resp, err := client.SendPeerMessage(r.Context(), historyReq)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]interface{}{
				"success": false,
				"message": fmt.Sprintf("failed to send chat history sync request: %v", err),
			})
			return
		}

		writeJSON(w, http.StatusOK, map[string]interface{}{
			"success":               true,
			"chat_jid":              req.ChatJID,
			"oldest_message_id":     oldestID,
			"oldest_timestamp":      ts.Format(time.RFC3339),
			"use_ms":                useMs,
			"requested_count":       req.Count,
			"current_message_count": totalCount,
			"request_id":            resp.ID,
		})
	})
}
