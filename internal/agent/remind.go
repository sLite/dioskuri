package agent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"dioskuri/internal/config"
	"dioskuri/internal/mail"
	"dioskuri/internal/report"
	"dioskuri/internal/schedule"
)

// Remind mails the backup reminder if a backup is overdue and every configured
// reminder that is pending. It returns how many mails were sent; a failing
// reminder does not stop the others.
func (a *Agent) Remind(ctx context.Context) (int, error) {
	var sent int
	var errs []error
	if ok, err := a.remindBackup(ctx); err != nil {
		errs = append(errs, fmt.Errorf("backup reminder: %w", err))
	} else if ok {
		sent++
	}
	for _, r := range a.cfg.Reminders {
		if ok, err := a.remindCustom(ctx, r); err != nil {
			errs = append(errs, fmt.Errorf("reminder %s: %w", r.Name, err))
		} else if ok {
			sent++
		}
	}
	return sent, errors.Join(errs...)
}

func (a *Agent) remindBackup(ctx context.Context) (bool, error) {
	enrolled, err := a.store.Disks(ctx)
	if err != nil {
		return false, err
	}
	if len(enrolled) == 0 {
		a.log.Info("no disks enrolled; no reminder")
		return false, nil
	}
	last, err := a.store.LastSuccess(ctx)
	if err != nil {
		return false, err
	}
	due := schedule.Next(enrolled, last, a.cfg.Schedule.DueDay)
	lastReminder, err := a.lastSent(ctx, "last_reminder")
	if err != nil {
		return false, err
	}
	now := a.now()
	repeat := time.Duration(a.cfg.Schedule.RepeatDays) * 24 * time.Hour
	if !schedule.ShouldRemind(due, lastReminder, now, repeat) {
		a.log.Debug("no reminder needed", "due", due.At)
		return false, nil
	}
	subject, body := report.Reminder(due, now, a.cfg.Web.BaseURL)
	if err := mail.Send(ctx, a.runner, mail.Message{From: a.cfg.Mail.From, To: a.cfg.Mail.To, Subject: subject, Body: body}); err != nil {
		return false, err
	}
	a.log.Info("reminder sent", "disk", due.Disk, "to", a.cfg.Mail.To)
	return true, a.store.SetMeta(ctx, "last_reminder", now.Format(time.RFC3339))
}

func (a *Agent) remindCustom(ctx context.Context, r config.Reminder) (bool, error) {
	key := "reminder:" + r.Name
	lastSent, err := a.lastSent(ctx, key)
	if err != nil {
		return false, err
	}
	now := a.now()
	rec := schedule.Recurrence{Month: time.Month(r.Month), Day: r.Day}
	if !rec.Pending(lastSent, now) {
		a.log.Debug("reminder not pending", "reminder", r.Name, "last_sent", lastSent)
		return false, nil
	}
	subject, body := report.Custom(r.Subject, r.Body)
	if err := mail.Send(ctx, a.runner, mail.Message{From: a.cfg.Mail.From, To: a.cfg.Mail.To, Subject: subject, Body: body}); err != nil {
		return false, err
	}
	a.log.Info("reminder sent", "reminder", r.Name, "to", a.cfg.Mail.To)
	return true, a.store.SetMeta(ctx, key, now.Format(time.RFC3339))
}

// lastSent reads a reminder timestamp from meta; zero if never sent.
func (a *Agent) lastSent(ctx context.Context, key string) (time.Time, error) {
	v, err := a.store.Meta(ctx, key)
	if err != nil || v == "" {
		return time.Time{}, err
	}
	t, _ := time.Parse(time.RFC3339, v)
	return t, nil
}
