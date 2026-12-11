package stores

import (
	"context"
	"errors"
	"time"

	"github.com/nickheyer/distroface/internal/db"
	"gorm.io/gorm"
)

// False when another instance already fired this workflow minute
func (s *Store) ClaimActionsScheduleFire(ctx context.Context, repoID, path string, minute time.Time) (bool, error) {
	row := &db.ActionsScheduleFire{RepoID: repoID, Path: path, Minute: minute.UTC().Truncate(time.Minute).Unix()}
	err := s.db.WithContext(ctx).Create(row).Error
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return false, nil
	}
	return err == nil, err
}

// Drops markers of minutes before the cutoff
func (s *Store) PruneActionsScheduleFires(ctx context.Context, before time.Time) error {
	return s.db.WithContext(ctx).Where("minute < ?", before.UTC().Unix()).Delete(&db.ActionsScheduleFire{}).Error
}
