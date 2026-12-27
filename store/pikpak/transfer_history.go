package pikpak

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Bound best-effort history cleanup independently from the existing file trash.
const transferHistoryTimeout = 5 * time.Second

// The tasks endpoint accepts a comma-separated list; never allow a returned
// task ID to act as more than one ID.
func validTransferTaskID(id string) bool {
	return id != "" && !strings.ContainsAny(id, ", \t\r\n")
}

// Discover only completed offline transfers referencing this exact file ID.
// Names, hashes, other folders, reference resources and active tasks are not
// evidence of ownership of the transfer record.
func (s *StoreClient) completedTransferTaskIDs(ctx Ctx, fileID string) ([]string, error) {
	if fileID == "" {
		return nil, nil
	}
	bounded, cancel := context.WithTimeout(ctx.GetContext(), transferHistoryTimeout)
	defer cancel()
	ctx.Context = bounded
	ctx.Query = nil
	var matches []string
	seenIDs := map[string]bool{}
	seenPages := map[string]bool{}
	pageToken := ""
	for {
		params := &ListTasksParams{Ctx: ctx, Type: "offline", Limit: 200, PageToken: pageToken, Filters: map[string]map[string]any{"phase": {"in": FilePhaseComplete}}}
		res, err := s.client.ListTasks(params)
		if err != nil {
			return nil, err
		}
		for _, task := range res.Data.Tasks {
			if task.FileId != fileID || task.Phase != FilePhaseComplete || (task.Type != "" && task.Type != "offline") || !validTransferTaskID(task.Id) || seenIDs[task.Id] {
				continue
			}
			if task.UserId != "" && (params.auth == nil || task.UserId != params.auth.UserId) {
				continue
			}
			seenIDs[task.Id] = true
			matches = append(matches, task.Id)
		}
		pageToken = res.Data.NextPageToken
		if pageToken == "" {
			return matches, nil
		}
		if seenPages[pageToken] {
			return nil, errors.New("repeated transfer history page token")
		}
		seenPages[pageToken] = true
		if err := bounded.Err(); err != nil {
			return nil, err
		}
	}
}

// Delete one verified completed task *record* without deleting its file.
// The false flag is not caller-configurable, and each request targets one ID.
func (c APIClient) deleteTransferTaskHistory(ctx Ctx, id string) error {
	if !validTransferTaskID(id) {
		return errors.New("invalid transfer task ID")
	}
	if err := c.withAccessToken(&ctx); err != nil {
		return err
	}
	if err := c.withCaptchaToken(&ctx, http.MethodDelete, "/drive/v1/tasks"); err != nil {
		return err
	}
	// Do not forward any caller body/form that could conflict with this fixed flag.
	ctx.Form, ctx.JSON, ctx.MultiPartForm, ctx.Body = nil, nil, nil, nil
	ctx.Query = &url.Values{"task_ids": {id}, "delete_files": {"false"}}
	response := &ResponseContainer{}
	_, err := c.DriveRequest(http.MethodDelete, "/drive/v1/tasks", &ctx, response)
	return err
}

func (s *StoreClient) cleanupCompletedTransfers(ctx Ctx, ids []string) {
	if len(ids) == 0 {
		return
	}
	bounded, cancel := context.WithTimeout(ctx.GetContext(), transferHistoryTimeout)
	defer cancel()
	ctx.Context = bounded
	removed := 0
	for _, id := range ids {
		if bounded.Err() != nil {
			break
		}
		if err := s.client.deleteTransferTaskHistory(ctx, id); err == nil {
			removed++
		}
	}
	if removed != len(ids) {
		log.Warn("PikPak transfer history cleanup incomplete", "matched", len(ids), "removed", removed)
	} else {
		log.Info("PikPak transfer history cleanup complete", "removed", removed)
	}
}
