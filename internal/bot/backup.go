package bot

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"financer/internal/storage"
	"financer/internal/tg"
)

// maxBackupSize is the largest file a bot can download via the Bot API.
const maxBackupSize = 20 << 20

func (b *Bot) showBackup(r *req) {
	b.show(r, `💾 <b>Резервная копия</b>

Все ваши данные — счета, операции, категории, зарплата, отпуска и плановые расходы — одним файлом.

Чтобы восстановить данные, просто отправьте этот файл боту: я покажу, что в нём, и попрошу подтверждения.`, kb(
		row(btn("📤 Скачать копию", "s:bkx")),
		row(btn("« Назад", "s:m")),
	))
}

// sendBackup sends the user's data as a file; suffix is appended to the file name.
func (b *Bot) sendBackup(r *req, suffix, caption string) error {
	data, err := b.store.ExportUser(r.uid)
	if err != nil {
		return err
	}
	name := "financer-backup-" + time.Now().In(b.cfg.Location).Format("2006-01-02") + suffix + ".db"
	return b.api.SendDocument(r.ctx, r.chatID, name, data, caption)
}

func (b *Bot) exportBackup(r *req) {
	if err := b.sendBackup(r, "", "💾 Резервная копия. Чтобы восстановить данные, отправьте этот файл боту."); err != nil {
		slog.Error("резервная копия", "user", r.uid, "err", err)
		r.toast = "⚠️ Не удалось отправить файл, попробуйте позже"
		return
	}
	r.toast = "Файл отправлен"
}

// onDocument reads a backup sent by the user and asks to confirm the restore.
func (b *Bot) onDocument(r *req, s *session, doc *tg.Document) {
	s.cancelInput()
	s.restore, s.restoreMsgID = nil, 0
	if doc.FileSize > maxBackupSize {
		b.send(r, "⚠️ Файл слишком большой: Telegram позволяет боту скачивать файлы до 20 МБ.", nil)
		return
	}
	data, err := b.download(r, doc.FileID)
	if err != nil {
		slog.Error("загрузка файла", "user", r.uid, "err", err)
		b.send(r, "⚠️ Не удалось скачать файл, попробуйте ещё раз.", nil)
		return
	}
	u, err := b.store.ReadBackup(data, r.uid)
	switch {
	case errors.Is(err, storage.ErrNewerSchema):
		b.send(r, "⚠️ Копия сделана более новой версией бота. Обновите бота и попробуйте снова.", nil)
		return
	case errors.Is(err, storage.ErrNotBackup):
		slog.Info("файл не принят как резервная копия", "user", r.uid, "err", err)
		b.send(r, "⚠️ Это не резервная копия бота. Файл копии можно получить в ⚙️ Настройки → 💾 Резервная копия.", nil)
		return
	case err != nil:
		slog.Error("чтение резервной копии", "user", r.uid, "err", err)
		b.send(r, "⚠️ Не удалось прочитать файл, попробуйте ещё раз.", nil)
		return
	}

	s.restore = u
	s.restoreMsgID = b.send(r, "📥 <b>Восстановление из копии</b>\n\n"+backupSummary(u, b.cfg.Location)+
		"\n\n⚠️ Все ваши текущие данные будут <b>заменены</b> данными из файла. Перед заменой я пришлю копию текущих данных.",
		kb(row(btn("✅ Восстановить", "s:bkr"), btn("✖ Отмена", "s:bkc"))))
}

func (b *Bot) download(r *req, fileID string) ([]byte, error) {
	f, err := b.api.GetFile(r.ctx, fileID)
	if err != nil {
		return nil, err
	}
	if f.FileSize > maxBackupSize {
		return nil, fmt.Errorf("файл %d байт", f.FileSize)
	}
	return b.api.DownloadFile(r.ctx, f.FilePath, maxBackupSize)
}

func backupSummary(u *storage.User, loc *time.Location) string {
	text := fmt.Sprintf("В файле: счетов — %d, операций — %d.", len(u.ActiveAccounts()), len(u.Transactions))
	if n := len(u.Transactions); n > 0 {
		first, last := u.Transactions[0].CreatedAt, u.Transactions[0].CreatedAt
		for _, t := range u.Transactions {
			first, last = minTime(first, t.CreatedAt), maxTime(last, t.CreatedAt)
		}
		text += fmt.Sprintf("\nОперации с %s по %s.", first.In(loc).Format("02.01.2006"), last.In(loc).Format("02.01.2006"))
	}
	return text
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func (b *Bot) confirmRestore(r *req, s *session) {
	u := s.restore
	if u == nil || s.restoreMsgID != r.msgID {
		b.stale(r)
		return
	}
	if err := b.sendBackup(r, "-before-restore", "💾 Копия данных до восстановления — на случай, если захотите вернуть их."); err != nil {
		slog.Error("копия перед восстановлением", "user", r.uid, "err", err)
		b.show(r, "⚠️ Не удалось сохранить копию текущих данных, восстановление отменено. Попробуйте ещё раз.", nil)
		return
	}
	// After RestoreUser the user belongs to the store and must not be read directly.
	summary := backupSummary(u, b.cfg.Location)
	if err := b.store.RestoreUser(u); err != nil {
		b.fail(r, err)
		return
	}
	s.reset()
	b.show(r, "✅ <b>Данные восстановлены</b>\n\n"+summary, nil)
	r.msgID = 0
	b.showBalance(r)
	r.toast = "Данные восстановлены"
}

func (b *Bot) cancelRestore(r *req, s *session) {
	s.restore, s.restoreMsgID = nil, 0
	b.show(r, "Восстановление отменено.", nil)
}
