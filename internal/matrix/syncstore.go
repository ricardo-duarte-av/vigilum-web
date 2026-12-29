package matrix

import (
	"context"

	"maunium.net/go/mautrix/id"

	"github.com/ricardo-duarte-av/vigilum-web/internal/store"
)

// syncStore keeps the sync position in the settings table, so a restart
// carries on where it stopped instead of replaying the rooms' history.
type syncStore struct{ st *store.Store }

func (s syncStore) SaveFilterID(ctx context.Context, _ id.UserID, filterID string) error {
	return s.st.SetSetting(ctx, settingFilterID, filterID)
}

func (s syncStore) LoadFilterID(ctx context.Context, _ id.UserID) (string, error) {
	v, _, err := s.st.GetSetting(ctx, settingFilterID)
	return v, err
}

func (s syncStore) SaveNextBatch(ctx context.Context, _ id.UserID, token string) error {
	return s.st.SetSetting(ctx, settingNextBatch, token)
}

func (s syncStore) LoadNextBatch(ctx context.Context, _ id.UserID) (string, error) {
	v, _, err := s.st.GetSetting(ctx, settingNextBatch)
	return v, err
}
