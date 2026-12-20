package store

import "context"

// SetSettings 一起提交相互依赖的设置，避免只更新其中一项。
func (q *Queries) SetSettings(ctx context.Context, settings ...SetSettingParams) error {
	return q.inTx(ctx, func(tx *Queries) error {
		for _, s := range settings {
			if err := tx.SetSetting(ctx, s); err != nil {
				return err
			}
		}
		return nil
	})
}
