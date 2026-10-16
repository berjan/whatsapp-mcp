package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

// ProfilePictureResponse tells whether a WhatsApp user has a profile picture they show us.
// URL is a signed WhatsApp CDN link that expires after a while: download it right away.
type ProfilePictureResponse struct {
	Success    bool   `json:"success"`
	Message    string `json:"message,omitempty"`
	JID        string `json:"jid,omitempty"`
	HasPicture bool   `json:"has_picture"`
	// Why there is no picture: not_set, hidden or unchanged (existing_id is still current)
	Reason string `json:"reason,omitempty"`
	URL    string `json:"url,omitempty"`
	ID     string `json:"id,omitempty"`
	Type   string `json:"type,omitempty"`
}

// profilePictureJID reads ?jid= or ?phone= (international, e.g. +31612345678 or 0031612345678).
func profilePictureJID(r *http.Request) (types.JID, string) {
	if jidStr := r.URL.Query().Get("jid"); jidStr != "" {
		jid, err := types.ParseJID(jidStr)
		if err != nil {
			return types.JID{}, "Invalid JID format"
		}
		return jid, ""
	}
	phone := r.URL.Query().Get("phone")
	digits := strings.Map(func(c rune) rune {
		if c >= '0' && c <= '9' {
			return c
		}
		return -1
	}, phone)
	digits = strings.TrimPrefix(digits, "00")
	if strings.HasPrefix(digits, "0") {
		return types.JID{}, "phone must be international, with country code"
	}
	if len(digits) < 8 || len(digits) > 15 {
		return types.JID{}, "jid or phone parameter is required"
	}
	return types.NewJID(digits, types.DefaultUserServer), ""
}

func registerProfilePictureHandlers(client *whatsmeow.Client) {
	http.HandleFunc("/api/profile-picture", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			json.NewEncoder(w).Encode(ProfilePictureResponse{Message: "Method not allowed"})
			return
		}
		jid, problem := profilePictureJID(r)
		if problem != "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(ProfilePictureResponse{Message: problem})
			return
		}
		if !client.IsConnected() || !client.IsLoggedIn() {
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(ProfilePictureResponse{Message: "WhatsApp is not connected"})
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		params := &whatsmeow.GetProfilePictureParams{
			Preview:    r.URL.Query().Get("preview") == "1",
			ExistingID: r.URL.Query().Get("existing_id"),
		}
		info, err := client.GetProfilePictureInfo(ctx, jid, params)
		response := ProfilePictureResponse{Success: true, JID: jid.String()}
		switch {
		case errors.Is(err, whatsmeow.ErrProfilePictureNotSet):
			response.Reason = "not_set"
		case errors.Is(err, whatsmeow.ErrProfilePictureUnauthorized):
			response.Reason = "hidden"
		case err != nil:
			w.WriteHeader(http.StatusBadGateway)
			json.NewEncoder(w).Encode(ProfilePictureResponse{JID: jid.String(), Message: err.Error()})
			return
		case info == nil:
			response.Reason = "unchanged"
		default:
			response.HasPicture = true
			response.URL = info.URL
			response.ID = info.ID
			response.Type = info.Type
		}
		json.NewEncoder(w).Encode(response)
	})
}

func profilePictureDiscoveryEndpoints() []APIEndpoint {
	return []APIEndpoint{
		{
			Path:        "/api/profile-picture",
			Method:      "GET",
			Description: "Profile picture of a WhatsApp user: a short-lived download URL, or has_picture=false with a reason",
			Parameters: map[string]string{
				"phone":       "International phone number, e.g. +31612345678 (this or jid)",
				"jid":         "WhatsApp JID (this or phone)",
				"preview":     "1 for the small thumbnail instead of the full picture (optional)",
				"existing_id": "Picture id you already have; reason=unchanged when it is still current (optional)",
			},
		},
	}
}
