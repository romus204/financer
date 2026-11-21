package bot

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"financer/internal/money"
	"financer/internal/storage"
)

const (
	maxPlannedExpenses = 30
	maxExpenseName     = 30
)

func (b *Bot) showPlannedExpenses(r *req, prefix string) {
	now, today := b.planToday()
	d := b.planSnapshot(r, today)
	var sb strings.Builder
	sb.WriteString(prefix + "🧾 <b>Плановые расходы</b>\n")
	k := kb()
	if len(d.expenses) == 0 {
		sb.WriteString("\nПока нет ни одного.\n")
	}
	for _, e := range d.expenses {
		fmt.Fprintf(&sb, "\n%s — <b>%s</b> · %s", esc(e.Name), money.Format(e.Amount, e.Currency), expenseWhen(e, now))
		k.Add(btn("✖ "+truncate(e.Name, 25), "p:ed:"+strconv.FormatInt(e.ID, 10)))
	}
	if auto := autoExpenses(d, now); auto != "" {
		sb.WriteString("\n\n<b>Учитываются автоматически</b>\n" + auto)
	}
	sb.WriteString("\n\n<i>Здесь — крупные и регулярные платежи: аренда, коммуналка, подписки, разовые покупки. Если такой расход уже записан сегодня, в прогнозе он второй раз не посчитается.</i>")
	if len(d.expenses) > 0 {
		sb.WriteString("\n<i>Нажмите на расход, чтобы удалить его.</i>")
	}
	k.Add(btn("➕ Добавить расход", "p:ea"), btn("« Назад", "p:m"))
	b.show(r, sb.String(), k)
}

// expenseWhen describes when a planned expense is due: «каждый месяц 10-го» or «25 декабря».
func expenseWhen(e storage.PlannedExpense, now time.Time) string {
	if e.Day > 0 {
		return fmt.Sprintf("каждый месяц %d-го", e.Day)
	}
	return dateLabel(e.Date, now)
}

// autoExpenses lists the loan and credit card payments taken into the forecast.
func autoExpenses(d planData, now time.Time) string {
	var lines []string
	for _, dp := range d.debts {
		a := dp.acc
		switch {
		case a.Kind == storage.KindLoan && a.PaymentAmount > 0 && a.PaymentDay > 0:
			lines = append(lines, fmt.Sprintf("%s — %s · каждый месяц %d-го", accLabel(&a), money.Format(a.PaymentAmount, a.Currency), a.PaymentDay))
		case a.Kind == storage.KindCredit && a.MinPayment > 0 && !a.MinPaymentDue.IsZero():
			if left := minPaymentLeft(&a, dp.balance, dp.paid); left > 0 {
				lines = append(lines, fmt.Sprintf("%s — мин. платёж %s до %s", accLabel(&a), money.Format(left, a.Currency), dayMonth(a.MinPaymentDue, now)))
			}
		}
	}
	return strings.Join(lines, "\n")
}

func (b *Bot) cbPlannedExpense(r *req, s *session, p []string) {
	switch arg(p, 0) {
	case "e":
		s.cancelInput()
		b.showPlannedExpenses(r, "")

	case "ea":
		s.reset()
		n := 0
		b.store.View(r.uid, func(u *storage.User) { n = len(u.PlannedExpenses) })
		if n >= maxPlannedExpenses {
			b.show(r, fmt.Sprintf("Можно запланировать не больше %d расходов.", maxPlannedExpenses), kb(row(btn("« Назад", "p:e"))))
			return
		}
		s.plan = &planDraft{}
		s.step = stepExpName
		b.show(r, "🧾 Что за расход? Например <i>Аренда</i>, <i>Коммуналка</i>, <i>Подписки</i> или <i>Билеты</i>.", kb(row(btn("❌ Отмена", "p:e"))))

	case "ed":
		s.cancelInput()
		id := argInt(p, 1)
		if err := b.store.Update(r.uid, func(u *storage.User) error {
			if !u.DeletePlannedExpense(id) {
				return userError("Расход уже удалён.")
			}
			return nil
		}); err != nil {
			b.fail(r, err)
			return
		}
		r.toast = "Расход удалён"
		b.showPlannedExpenses(r, "")
	}
}

func (b *Bot) inputPlannedExpense(r *req, s *session, text string) {
	if s.plan == nil {
		s.reset()
		return
	}
	cancel := kb(row(btn("❌ Отмена", "p:e")))
	now, today := b.planToday()

	switch s.step {
	case stepExpName:
		name, ok := cleanText(text, maxExpenseName)
		if !ok {
			b.send(r, fmt.Sprintf("Название должно быть от 1 до %d символов.", maxExpenseName), cancel)
			return
		}
		s.plan.name = name
		s.step = stepExpAmount
		var base string
		b.store.View(r.uid, func(u *storage.User) { base = u.BaseCurrency })
		b.show(r, fmt.Sprintf("🧾 Сколько? Введите сумму в %s или с валютой, например <code>20$</code>.", currencyLabel(base)), cancel)

	case stepExpAmount:
		in, err := money.ParseInput(text)
		if err != nil || in.Sign < 0 || in.Note != "" {
			b.send(r, "Не понял сумму. Пример: <code>40000</code> или <code>20$</code>", cancel)
			return
		}
		cur := in.Currency
		if cur == "" {
			b.store.View(r.uid, func(u *storage.User) { cur = u.BaseCurrency })
		}
		s.plan.amount, s.plan.currency = in.Amount, cur
		s.step = stepExpWhen
		b.show(r, "🧾 Когда? Введите день месяца, если платёж каждый месяц, например <code>10</code>, или дату, если разовый, — <code>25.12</code>.", cancel)

	case stepExpWhen:
		e := storage.PlannedExpense{Name: s.plan.name, Amount: s.plan.amount, Currency: s.plan.currency}
		if d, err := strconv.Atoi(strings.TrimSpace(text)); err == nil && !strings.ContainsAny(text, "+-") {
			if d < 1 || d > 31 {
				b.send(r, "День месяца — число от 1 до 31.", cancel)
				return
			}
			e.Day = d
		} else {
			d, ok := parseDate(text, today)
			if !ok || d.Before(today) || d.After(today.AddDate(maxPlanYears, 0, 0)) {
				b.send(r, "Не понял. Введите день месяца, например <code>10</code>, или будущую дату, например <code>25.12</code>.", cancel)
				return
			}
			e.Date = d
		}
		err := b.store.Update(r.uid, func(u *storage.User) error {
			// One-off expenses in the past no longer affect any forecast.
			for _, old := range slices.Clone(u.PlannedExpenses) {
				if old.Day == 0 && old.Date.Before(today) {
					u.DeletePlannedExpense(old.ID)
				}
			}
			if len(u.PlannedExpenses) >= maxPlannedExpenses {
				return userError(fmt.Sprintf("Можно запланировать не больше %d расходов.", maxPlannedExpenses))
			}
			u.AddPlannedExpense(e)
			return nil
		})
		s.reset()
		if err != nil {
			b.fail(r, err)
			return
		}
		b.showPlannedExpenses(r, fmt.Sprintf("✅ Добавлено: %s — %s, %s.\n\n", esc(e.Name), money.Format(e.Amount, e.Currency), expenseWhen(e, now)))
	}
}
