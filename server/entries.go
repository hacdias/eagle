package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"

	"github.com/samber/lo"
	"go.hacdias.com/eagle/core"
	"gorm.io/gorm"
)

func (s *Server) getEntrySyndicationContext(e *core.Entry) *SyndicationContext {
	ctx := &SyndicationContext{}

	ctx.Photos = sync.OnceValues(func() ([]*Photo, error) {
		var photos []*Photo
		for _, p := range e.Photos {
			data, mimetype, err := s.media.GetImage(p.URL)
			if err != nil {
				return nil, err
			}

			photo := &Photo{
				Data:     data,
				MimeType: mimetype,
				Title:    p.Title,
				Alt:      p.Alt,
				Width:    p.Width,
				Height:   p.Height,
			}

			photos = append(photos, photo)
		}
		return photos, nil
	})

	ctx.Thumbnail = sync.OnceValues(func() (*Photo, error) {
		thumbnail, err := s.getEntryThumbnail(e)
		if err != nil {
			return nil, fmt.Errorf("failed to get thumbnail: %w", err)
		}
		return thumbnail, nil
	})

	return ctx
}

// getEntryThumbnail returns the og:image of the built entry. It returns nil if
// the entry is not built, e.g. when it is deleted, or has no og:image.
func (s *Server) getEntryThumbnail(e *core.Entry) (*Photo, error) {
	doc, err := s.getDocument(filepath.Join(e.RelPermalink, "index.html"))
	if os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}

	meta := func(property string) string {
		return doc.Find(fmt.Sprintf("meta[property='%s']", property)).AttrOr("content", "")
	}

	ogImage := meta("og:image")
	if ogImage == "" {
		return nil, nil
	}

	u, err := url.Parse(ogImage)
	if err != nil {
		return nil, err
	}

	data, err := s.staticFs.Load().ReadFile(u.Path)
	if err != nil {
		return nil, err
	}

	thumbnail := &Photo{
		Data:     data,
		MimeType: http.DetectContentType(data),
		Alt:      meta("og:image:alt"),
	}

	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err == nil {
		thumbnail.Width = config.Width
		thumbnail.Height = config.Height
	}

	return thumbnail, nil
}

// syndicate syndicates the entry, and returns whether it saved new syndications.
func (s *Server) syndicate(e *core.Entry, syndicators []string, status string) (bool, error) {
	if !e.IsPost() {
		return false, nil
	}

	// Include syndicators that have already been used for this post
	for name, syndicator := range s.syndicators {
		if syndicator.IsSyndicated(e) {
			syndicators = append(syndicators, name)
		}
	}

	syndicators = lo.Uniq(syndicators)
	if len(syndicators) == 0 {
		return false, nil
	}

	// Get the syndication context
	syndicationContext := s.getEntrySyndicationContext(e)
	syndicationContext.Status = status

	var errs error

	s.log.Infow("syndicating entry", "id", e.ID, "syndicators", syndicators)

	// Do the actual syndication
	for _, name := range syndicators {
		if syndicator, ok := s.syndicators[name]; ok {
			err := syndicator.Syndicate(context.Background(), e, syndicationContext)
			if err != nil {
				errs = errors.Join(errs, fmt.Errorf("failed to syndicate %s to %s: %w", e.ID, name, err))
				continue
			}
		}
	}

	// Ensure uniqueness and that it always yields the same result
	e.Syndications = lo.Uniq(e.Syndications)
	sort.Strings(e.Syndications)

	// Syndicating takes a while: only save the syndications on top of the most
	// recent version of the entry, so that changes made meanwhile are kept.
	changed := true
	if fresh, err := s.core.GetEntry(e.ID); err == nil {
		changed = !slices.Equal(fresh.Syndications, e.Syndications)
		fresh.Syndications = e.Syndications
		e = fresh
	}

	if changed {
		err := s.core.SaveEntry(e)
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("failed to save entry after syndication: %w", err))
		}
	}
	s.log.Infow("syndicated entry", "id", e.ID)
	return changed, errs
}

func (s *Server) saveEntryWithHooks(e *core.Entry, options postSaveEntryOptions) error {
	err := s.preSaveEntry(e)
	if err != nil {
		return err
	}

	err = s.core.SaveEntry(e)
	if err != nil {
		return err
	}

	err = s.core.Build(e.Deleted())
	if err != nil {
		return err
	}

	go s.postSaveEntry(e, options)
	return nil
}

func (s *Server) preSaveEntry(e *core.Entry) error {
	s.log.Infow("pre save entry hooks", "id", e.ID)

	for name, plugin := range s.plugins {
		hookPlugin, ok := plugin.(PreSaveHookPlugin)
		if !ok {
			continue
		}

		err := hookPlugin.PreSaveHook(e)
		if err != nil {
			return fmt.Errorf("plugin %s error: %w", name, err)
		}
	}

	return nil
}

type postSaveEntryOptions struct {
	isNew             bool
	skipBuild         bool
	syndicators       []string
	syndicationStatus string
	previousLinks     []string
}

func (s *Server) postSaveEntry(e *core.Entry, options postSaveEntryOptions) {
	s.log.Infow("post save entry hooks", "id", e.ID)

	// Syndications
	syndicators, syndicationStatus := s.updateSchedule(e, options.syndicators, options.syndicationStatus)
	syndicated, err := s.syndicate(e, syndicators, syndicationStatus)
	if err != nil {
		s.log.Errorw("errors occurred while syndicating", "id", e.ID, "err", err)
	}

	// Post-save hooks
	for name, plugin := range s.plugins {
		hookPlugin, ok := plugin.(PostSaveHookPlugin)
		if !ok {
			continue
		}

		err := hookPlugin.PostSaveHook(e, options.isNew)
		if err != nil {
			s.log.Errorw("plugin post save hook failed", "plugin", name, "err", err)
		}
	}

	// Search indexing
	if s.meilisearch != nil {
		var err error
		if e.Deleted() {
			err = s.meilisearch.Remove(e.ID)
		} else {
			err = s.meilisearch.Add(e)
		}
		if err != nil {
			s.log.Errorw("meilisearch sync failed", "err", err)
		}
	}

	// Rebuild with the new syndications. The entry itself was built before.
	if syndicated && !options.skipBuild && !e.Deleted() && !e.Draft && !e.Future() {
		s.build(false)
	}

	err = s.core.SendWebmentions(e, options.previousLinks...)
	if err != nil {
		s.log.Errorw("failed to send webmentions", "id", e.ID, "err", err)
	}
}

func (s *Server) updateSchedule(e *core.Entry, syndicators []string, status string) ([]string, string) {
	ctx := context.Background()
	db := s.core.DB()

	scheduled, err := db.GetScheduledEntry(ctx, e.ID)
	if err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			s.log.Errorw("failed to get scheduled entry", "id", e.ID, "err", err)
		}
		scheduled = nil
	}

	switch {
	case e.Deleted() || e.Draft:
		if scheduled != nil {
			err = db.DeleteScheduledEntry(ctx, e.ID)
			if err != nil {
				s.log.Errorw("failed to delete scheduled entry", "id", e.ID, "err", err)
			}
		}
		return nil, ""
	case e.Future():
		if scheduled == nil {
			scheduled = &core.ScheduledEntry{ID: e.ID}
		}
		scheduled.Date = e.Date
		scheduled.Syndicators = append(scheduled.Syndicators, syndicators...)
		// Existing syndications are deleted by syndicate. Re-create them once the
		// entry is published.
		for name, syndicator := range s.syndicators {
			if syndicator.IsSyndicated(e) {
				scheduled.Syndicators = append(scheduled.Syndicators, name)
			}
		}
		scheduled.Syndicators = lo.Uniq(scheduled.Syndicators)
		sort.Strings(scheduled.Syndicators)
		if status != "" {
			scheduled.SyndicationStatus = status
		}

		err = db.SaveScheduledEntry(ctx, scheduled)
		if err != nil {
			s.log.Errorw("failed to save scheduled entry", "id", e.ID, "err", err)
		}
		return nil, ""
	default:
		if scheduled == nil {
			return syndicators, status
		}

		err = db.DeleteScheduledEntry(ctx, e.ID)
		if err != nil {
			s.log.Errorw("failed to delete scheduled entry", "id", e.ID, "err", err)
		}
		if status == "" {
			status = scheduled.SyndicationStatus
		}
		return append(syndicators, scheduled.Syndicators...), status
	}
}

func (s *Server) publishScheduled() {
	entries, err := s.core.DB().GetDueScheduledEntries(context.Background(), time.Now())
	if err != nil {
		s.log.Errorw("failed to get due scheduled entries", "err", err)
		return
	}

	if len(entries) == 0 {
		return
	}

	s.log.Infow("publishing scheduled entries", "n", len(entries))
	s.build(false)

	for _, scheduled := range entries {
		e, err := s.core.GetEntry(scheduled.ID)
		if os.IsNotExist(err) {
			err = s.core.DB().DeleteScheduledEntry(context.Background(), scheduled.ID)
			if err != nil {
				s.log.Errorw("failed to delete scheduled entry", "id", scheduled.ID, "err", err)
			}
			continue
		} else if err != nil {
			s.log.Errorw("failed to open scheduled entry", "id", scheduled.ID, "err", err)
			continue
		}

		// updateSchedule merges the stored syndicators.
		s.postSaveEntry(e, postSaveEntryOptions{
			isNew: true,
		})
		time.Sleep(time.Second)
	}
}
