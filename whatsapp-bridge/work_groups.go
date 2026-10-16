package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type WorkGroupsConfig struct {
	Profiles map[string]WorkProfile `yaml:"profiles"`
}

type WorkProfile struct {
	Label       string      `yaml:"label"`
	Description string      `yaml:"description"`
	Groups      []WorkGroup `yaml:"groups"`
}

type WorkGroup struct {
	Slug string `yaml:"slug"`
	Name string `yaml:"name"`
	JID  string `yaml:"jid,omitempty"`
}

type WorkProfileInfo struct {
	Slug        string `json:"slug"`
	Label       string `json:"label"`
	Description string `json:"description"`
}

type WorkProfilesResponse struct {
	Success  bool              `json:"success"`
	Profiles []WorkProfileInfo `json:"profiles"`
}

type ResolvedWorkGroup struct {
	Slug            string     `json:"slug"`
	Name            string     `json:"name"`
	JID             string     `json:"jid,omitempty"`
	Status          string     `json:"status"`
	MessageCount    int        `json:"message_count"`
	LastMessageTime *time.Time `json:"last_message_time,omitempty"`
}

type WorkGroupsResponse struct {
	Success bool                `json:"success"`
	Profile string              `json:"profile"`
	Label   string              `json:"label"`
	Groups  []ResolvedWorkGroup `json:"groups"`
}

type MessageFilter struct {
	ChatJIDs []string
	Since    *time.Time
	Before   *time.Time
	Query    string
	Page     int
	Limit    int
}

func workGroupsConfigPath() string {
	if path := os.Getenv("WORK_GROUPS_CONFIG"); path != "" {
		return path
	}
	return "/app/config/work-groups.yaml"
}

func loadWorkGroupsConfig() (*WorkGroupsConfig, error) {
	path := workGroupsConfigPath()
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var config WorkGroupsConfig
	if err := yaml.Unmarshal(data, &config); err != nil {
		return nil, err
	}
	if config.Profiles == nil {
		config.Profiles = map[string]WorkProfile{}
	}
	return &config, nil
}

func (store *MessageStore) resolveChatJIDByName(name string) (string, error) {
	var jid string
	err := store.db.QueryRow(
		"SELECT jid FROM chats WHERE name = ? LIMIT 1",
		name,
	).Scan(&jid)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return jid, err
}

func (store *MessageStore) getGroupStats(chatJID string) (int, *time.Time, error) {
	if chatJID == "" {
		return 0, nil, nil
	}

	var count int
	var lastMessageStr sql.NullString
	err := store.db.QueryRow(
		`SELECT COUNT(*), MAX(timestamp) FROM messages WHERE chat_jid = ?`,
		chatJID,
	).Scan(&count, &lastMessageStr)
	if err != nil {
		return 0, nil, err
	}

	if lastMessageStr.Valid && lastMessageStr.String != "" {
		for _, layout := range []string{
			time.RFC3339,
			"2006-01-02 15:04:05-07:00",
			"2006-01-02 15:04:05Z07:00",
		} {
			if t, parseErr := time.Parse(layout, lastMessageStr.String); parseErr == nil {
				return count, &t, nil
			}
		}
	}

	return count, nil, nil
}

func (store *MessageStore) resolveWorkGroup(group WorkGroup) ResolvedWorkGroup {
	jid := strings.TrimSpace(group.JID)
	status := "not_found"

	if jid == "" {
		resolved, err := store.resolveChatJIDByName(group.Name)
		if err != nil {
			return ResolvedWorkGroup{
				Slug:   group.Slug,
				Name:   group.Name,
				Status: "error",
			}
		}
		jid = resolved
	}

	if jid == "" {
		return ResolvedWorkGroup{
			Slug:   group.Slug,
			Name:   group.Name,
			Status: "not_found",
		}
	}

	count, lastMessage, err := store.getGroupStats(jid)
	if err != nil {
		return ResolvedWorkGroup{
			Slug:   group.Slug,
			Name:   group.Name,
			JID:    jid,
			Status: "error",
		}
	}

	if count == 0 {
		status = "no_messages"
	} else {
		status = "ok"
	}

	return ResolvedWorkGroup{
		Slug:            group.Slug,
		Name:            group.Name,
		JID:             jid,
		Status:          status,
		MessageCount:    count,
		LastMessageTime: lastMessage,
	}
}

func (store *MessageStore) resolveProfileGroups(profile WorkProfile) []ResolvedWorkGroup {
	groups := make([]ResolvedWorkGroup, 0, len(profile.Groups))
	for _, group := range profile.Groups {
		groups = append(groups, store.resolveWorkGroup(group))
	}
	return groups
}

func (store *MessageStore) GetMessagesWithFilter(filter MessageFilter) ([]MessageListItem, int, error) {
	if filter.Page < 1 {
		filter.Page = 1
	}
	if filter.Limit < 1 {
		filter.Limit = 50
	}
	if filter.Limit > 100 {
		filter.Limit = 100
	}

	offset := (filter.Page - 1) * filter.Limit

	where := make([]string, 0, 4)
	args := make([]interface{}, 0, 8)

	if len(filter.ChatJIDs) > 0 {
		placeholders := make([]string, len(filter.ChatJIDs))
		for i, jid := range filter.ChatJIDs {
			placeholders[i] = "?"
			args = append(args, jid)
		}
		where = append(where, fmt.Sprintf("m.chat_jid IN (%s)", strings.Join(placeholders, ", ")))
	}

	if filter.Since != nil {
		where = append(where, "m.timestamp >= ?")
		args = append(args, *filter.Since)
	}

	if filter.Before != nil {
		where = append(where, "m.timestamp <= ?")
		args = append(args, *filter.Before)
	}

	if filter.Query != "" {
		where = append(where, "m.content LIKE ?")
		args = append(args, "%"+filter.Query+"%")
	}

	whereClause := ""
	if len(where) > 0 {
		whereClause = "WHERE " + strings.Join(where, " AND ")
	}

	countQuery := fmt.Sprintf("SELECT COUNT(*) FROM messages m %s", whereClause)
	var total int
	if err := store.db.QueryRow(countQuery, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	query := fmt.Sprintf(`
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
		%s
		ORDER BY m.timestamp DESC
		LIMIT ? OFFSET ?
	`, whereClause)

	queryArgs := append(append([]interface{}{}, args...), filter.Limit, offset)
	rows, err := store.db.Query(query, queryArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	messages := make([]MessageListItem, 0)
	for rows.Next() {
		var msg MessageListItem
		if err := rows.Scan(
			&msg.ID,
			&msg.ChatJID,
			&msg.ChatName,
			&msg.Sender,
			&msg.Content,
			&msg.Timestamp,
			&msg.IsFromMe,
			&msg.MediaType,
			&msg.Filename,
		); err != nil {
			return nil, 0, err
		}
		messages = append(messages, msg)
	}

	return messages, total, nil
}

func parseMessageQueryParams(r *http.Request) MessageFilter {
	filter := MessageFilter{
		Page:  1,
		Limit: 50,
	}

	if pageStr := r.URL.Query().Get("page"); pageStr != "" {
		if page, err := strconv.Atoi(pageStr); err == nil && page > 0 {
			filter.Page = page
		}
	}

	if limitStr := r.URL.Query().Get("limit"); limitStr != "" {
		if limit, err := strconv.Atoi(limitStr); err == nil && limit > 0 && limit <= 100 {
			filter.Limit = limit
		}
	}

	// One chat, or several separated by commas (one person can have a phone and a @lid chat)
	for _, chatJID := range strings.Split(r.URL.Query().Get("chat_jid"), ",") {
		if chatJID = strings.TrimSpace(chatJID); chatJID != "" {
			filter.ChatJIDs = append(filter.ChatJIDs, chatJID)
		}
	}

	if sinceStr := strings.TrimSpace(r.URL.Query().Get("since")); sinceStr != "" {
		if since, err := time.Parse(time.RFC3339, sinceStr); err == nil {
			filter.Since = &since
		}
	}

	if beforeStr := strings.TrimSpace(r.URL.Query().Get("before")); beforeStr != "" {
		if before, err := time.Parse(time.RFC3339, beforeStr); err == nil {
			filter.Before = &before
		}
	}

	filter.Query = strings.TrimSpace(r.URL.Query().Get("q"))
	if filter.Query == "" {
		filter.Query = strings.TrimSpace(r.URL.Query().Get("query"))
	}

	return filter
}

func writeJSON(w http.ResponseWriter, status int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(payload)
}

func writeWorkGroupsUnavailable(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, map[string]interface{}{
		"success": false,
		"message": "work groups not configured",
	})
}

func collectProfileJIDs(groups []ResolvedWorkGroup) []string {
	jids := make([]string, 0, len(groups))
	for _, group := range groups {
		if group.JID != "" {
			jids = append(jids, group.JID)
		}
	}
	return jids
}

func findGroupBySlug(groups []ResolvedWorkGroup, slug string) (*ResolvedWorkGroup, bool) {
	for _, group := range groups {
		if group.Slug == slug {
			copy := group
			return &copy, true
		}
	}
	return nil, false
}

func registerWorkGroupHandlers(messageStore *MessageStore) {
	http.HandleFunc("/api/work/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		config, err := loadWorkGroupsConfig()
		if err != nil {
			writeWorkGroupsUnavailable(w)
			return
		}

		path := strings.TrimPrefix(r.URL.Path, "/api/work/")
		path = strings.Trim(path, "/")
		parts := []string{}
		if path != "" {
			parts = strings.Split(path, "/")
		}

		if len(parts) == 1 && parts[0] == "profiles" {
			profiles := make([]WorkProfileInfo, 0, len(config.Profiles))
			for slug, profile := range config.Profiles {
				profiles = append(profiles, WorkProfileInfo{
					Slug:        slug,
					Label:       profile.Label,
					Description: profile.Description,
				})
			}
			writeJSON(w, http.StatusOK, WorkProfilesResponse{
				Success:  true,
				Profiles: profiles,
			})
			return
		}

		if len(parts) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{
				"success": false,
				"message": "invalid work groups path",
			})
			return
		}

		profileSlug := parts[0]
		profile, ok := config.Profiles[profileSlug]
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]interface{}{
				"success": false,
				"message": fmt.Sprintf("profile %q not found", profileSlug),
			})
			return
		}

		resolvedGroups := messageStore.resolveProfileGroups(profile)

		if len(parts) == 2 && parts[1] == "groups" {
			writeJSON(w, http.StatusOK, WorkGroupsResponse{
				Success: true,
				Profile: profileSlug,
				Label:   profile.Label,
				Groups:  resolvedGroups,
			})
			return
		}

		if len(parts) == 2 && parts[1] == "messages" {
			filter := parseMessageQueryParams(r)
			filter.ChatJIDs = collectProfileJIDs(resolvedGroups)
			if len(filter.ChatJIDs) == 0 {
				writeJSON(w, http.StatusOK, MessageListResponse{
					Success:  true,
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

			messages, total, err := messageStore.GetMessagesWithFilter(filter)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, MessageListResponse{
					Success:  false,
					Messages: []MessageListItem{},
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
			return
		}

		if len(parts) == 2 && parts[1] == "search" {
			filter := parseMessageQueryParams(r)
			if filter.Query == "" {
				writeJSON(w, http.StatusBadRequest, map[string]interface{}{
					"success": false,
					"message": "query parameter q is required",
				})
				return
			}

			filter.ChatJIDs = collectProfileJIDs(resolvedGroups)
			messages, total, err := messageStore.GetMessagesWithFilter(filter)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, MessageListResponse{
					Success:  false,
					Messages: []MessageListItem{},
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
			return
		}

		if len(parts) == 4 && parts[1] == "groups" && parts[3] == "messages" {
			groupSlug := parts[2]
			group, ok := findGroupBySlug(resolvedGroups, groupSlug)
			if !ok {
				writeJSON(w, http.StatusNotFound, map[string]interface{}{
					"success": false,
					"message": fmt.Sprintf("group %q not found in profile %q", groupSlug, profileSlug),
				})
				return
			}

			if group.JID == "" {
				writeJSON(w, http.StatusOK, MessageListResponse{
					Success:  true,
					Messages: []MessageListItem{},
					Pagination: PaginationMetadata{
						Page:       1,
						Limit:      50,
						Total:      0,
						TotalPages: 0,
					},
				})
				return
			}

			filter := parseMessageQueryParams(r)
			filter.ChatJIDs = []string{group.JID}
			messages, total, err := messageStore.GetMessagesWithFilter(filter)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, MessageListResponse{
					Success:  false,
					Messages: []MessageListItem{},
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
			return
		}

		writeJSON(w, http.StatusNotFound, map[string]interface{}{
			"success": false,
			"message": "unknown work groups endpoint",
		})
	})
}

func workGroupDiscoveryEndpoints() []APIEndpoint {
	return []APIEndpoint{
		{
			Path:        "/api/work/profiles",
			Method:      "GET",
			Description: "List configured work group profiles",
		},
		{
			Path:        "/api/work/{profile}/groups",
			Method:      "GET",
			Description: "List groups for a work profile with resolved JIDs and stats",
		},
		{
			Path:        "/api/work/{profile}/messages",
			Method:      "GET",
			Description: "List messages across all groups in a work profile",
			Parameters: map[string]string{
				"page":   "Page number (default: 1)",
				"limit":  "Items per page, max 100 (default: 50)",
				"since":  "ISO-8601 timestamp filter (optional)",
				"before": "ISO-8601 timestamp filter (optional)",
				"q":      "Search message content (optional)",
			},
		},
		{
			Path:        "/api/work/{profile}/groups/{slug}/messages",
			Method:      "GET",
			Description: "List messages for a single configured group",
			Parameters: map[string]string{
				"page":   "Page number (default: 1)",
				"limit":  "Items per page, max 100 (default: 50)",
				"since":  "ISO-8601 timestamp filter (optional)",
				"before": "ISO-8601 timestamp filter (optional)",
				"q":      "Search message content (optional)",
			},
		},
		{
			Path:        "/api/work/{profile}/search",
			Method:      "GET",
			Description: "Search messages within all groups of a work profile",
			Parameters: map[string]string{
				"q":      "Search term (required)",
				"page":   "Page number (default: 1)",
				"limit":  "Items per page, max 100 (default: 50)",
				"since":  "ISO-8601 timestamp filter (optional)",
				"before": "ISO-8601 timestamp filter (optional)",
			},
		},
	}
}
