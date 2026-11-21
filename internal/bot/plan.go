package bot

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"financer/internal/income"
	"financer/internal/money"
	"financer/internal/storage"
	"financer/internal/workcal"
)

// planDraft is the salary, vacation or planned expense being entered.
type planDraft struct {
	accountID  int64
	name       string
	currency   string
	amount     int64
	advanceDay int
	vacStart   time.Time
}

const (
	maxForecastLines = 40 // Telegram limits a message to 4096 characters
	maxVacations     = 20
	maxVacDays       = 366
	maxPlanYears     = 2
	planHorizonMo    = 1 // the forecast screen shows payments until the end of the next month
)

var weekdayShort = [...]string{"вс", "пн", "вт", "ср", "чт", "пт", "сб"}

// planData is a snapshot of what the forecast needs, taken inside View.
type planData struct {
	salary    *storage.Salary
	accLabel  string
	vacations []storage.Vacation
	expenses  []storage.PlannedExpense
	debts     []debtPlan
	own       map[string]int64 // own money (not debts) per currency
	todayIn   []int64          // incomes recorded today on the salary account
	todayOut  []amountIn       // expenses recorded today
	base      string
}

type amountIn struct {
	amount   int64
	currency string
}

// debtPlan is a loan or a credit card with its scheduled payments.
type debtPlan struct {
	acc       storage.Account
	balance   int64
	paid      int64 // credit card: money put on it since the statement
	paidToday int64 // loan: money put on it today
}

func (b *Bot) planSnapshot(r *req, today time.Time) planData {
	var d planData
	b.store.View(r.uid, func(u *storage.User) {
		d.base = u.BaseCurrency
		d.vacations = slices.Clone(u.Vacations)
		d.expenses = slices.Clone(u.PlannedExpenses)
		d.own = map[string]int64{}
		dayStart := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, b.cfg.Location)
		bal := u.Balances()
		for _, a := range u.ActiveAccounts() {
			switch {
			case !a.Kind.IsDebt():
				d.own[a.Currency] += bal[a.ID]
			case bal[a.ID] < 0:
				dp := debtPlan{acc: *a, balance: bal[a.ID], paidToday: u.PaidSince(a.ID, dayStart)}
				if a.MinPayment > 0 {
					dp.paid = u.PaidSince(a.ID, a.StatementAt)
				}
				d.debts = append(d.debts, dp)
			}
		}
		for _, t := range u.Transactions {
			if t.Type != storage.TxExpense || t.CreatedAt.Before(dayStart) {
				continue
			}
			if a := u.Account(t.AccountID); a != nil {
				d.todayOut = append(d.todayOut, amountIn{t.Amount, a.Currency})
			}
		}
		if u.Salary == nil {
			return
		}
		sal := *u.Salary
		d.salary = &sal
		d.accLabel, _ = accRef(u, sal.AccountID)
		for _, t := range u.Transactions {
			if t.Type == storage.TxIncome && t.AccountID == sal.AccountID && !t.CreatedAt.Before(dayStart) {
				d.todayIn = append(d.todayIn, t.Amount)
			}
		}
	})
	return d
}

// empty reports whether there is nothing to forecast.
func (d planData) empty() bool {
	return d.salary == nil && len(d.expenses) == 0 && !slices.ContainsFunc(d.debts, func(dp debtPlan) bool {
		return (dp.acc.PaymentAmount > 0 && dp.acc.PaymentDay > 0) || dp.acc.MinPayment > 0
	})
}

// closeTo reports whether a recorded amount is about the planned one: bonuses,
// deductions and price changes make them differ, so a quarter either way matches.
func closeTo(v, planned int64) bool { return v*4 >= planned*3 && v*4 <= planned*5 }

// upcoming returns the payments from today to the given date. A payment due today is
// left out once an income of about the same amount has been recorded on the salary
// account today: it is already in the balance. received reports whether one was.
func (d planData) upcoming(today, until time.Time) (ps []income.Payment, received bool) {
	if d.salary == nil {
		return nil, false
	}
	incomes := slices.Clone(d.todayIn)
	for _, p := range income.Schedule(*d.salary, d.vacations, today, until) {
		if p.Date.Equal(today) {
			if i := slices.IndexFunc(incomes, func(v int64) bool { return closeTo(v, p.Amount) }); i >= 0 {
				incomes = slices.Delete(incomes, i, i+1)
				received = true
				continue
			}
		}
		ps = append(ps, p)
	}
	return ps, received
}

// event is a single line of the forecast: an income or an expense.
type event struct {
	date     time.Time
	amount   int64 // negative for expenses
	currency string
	what     string
	note     string
}

// events merges the planned incomes and expenses from today to until, sorted by date;
// on the same day incomes go first. done reports that some of today's were already recorded.
func (d planData) events(today, until, now time.Time) (evs []event, done bool) {
	ps, received := d.upcoming(today, until)
	for _, p := range ps {
		evs = append(evs, event{p.Date, p.Amount, d.salary.Currency, paymentWhat(p, now), paymentNote(p)})
	}
	exps, paid := d.plannedExpenses(today, until)
	evs = append(evs, exps...)
	slices.SortStableFunc(evs, func(a, b event) int { return a.date.Compare(b.date) })
	return evs, received || paid
}

// plannedExpenses returns the user's planned expenses, the loan payments and the credit
// card minimum payments from today to until. An expense due today is left out once one of
// about the same amount has been recorded; paid reports whether one was.
func (d planData) plannedExpenses(today, until time.Time) (evs []event, paid bool) {
	spent := slices.Clone(d.todayOut)
	add := func(date time.Time, amount int64, cur, what, note string) {
		if date.Before(today) || date.After(until) || amount <= 0 {
			return
		}
		evs = append(evs, event{date, -amount, cur, what, note})
	}
	for _, e := range d.expenses {
		if e.Day == 0 {
			if e.Date.Equal(today) && takeSpent(&spent, e.Amount, e.Currency) {
				paid = true
				continue
			}
			add(e.Date, e.Amount, e.Currency, esc(e.Name), "")
			continue
		}
		for m := monthOf(today); !m.After(until); m = m.AddDate(0, 1, 0) {
			date := dayIn(m, e.Day)
			if date.Equal(today) && takeSpent(&spent, e.Amount, e.Currency) {
				paid = true
				continue
			}
			add(date, e.Amount, e.Currency, esc(e.Name), "")
		}
	}
	for _, dp := range d.debts {
		a := dp.acc
		switch {
		case a.Kind == storage.KindLoan && a.PaymentAmount > 0 && a.PaymentDay > 0:
			left := -dp.balance // payments stop once the loan is repaid
			for m := monthOf(today); !m.After(until) && left > 0; m = m.AddDate(0, 1, 0) {
				date := dayIn(m, a.PaymentDay)
				amount := min(a.PaymentAmount, left)
				// The balance already includes today's payment, so it is compared with the
				// payment due before it; paying more, e.g. ahead of schedule, counts too.
				if date.Equal(today) && dp.paidToday*4 >= min(a.PaymentAmount, left+dp.paidToday)*3 {
					paid = true
					continue
				}
				if !date.Before(today) {
					left -= amount
				}
				add(date, amount, a.Currency, accLabel(&a), "платёж по кредиту")
			}
		case a.Kind == storage.KindCredit && a.MinPayment > 0 && !a.MinPaymentDue.IsZero():
			left := minPaymentLeft(&a, dp.balance, dp.paid)
			date, note := a.MinPaymentDue, "мин. платёж по кредитке"
			if date.Before(today) {
				date, note = today, "⚠️ просроченный мин. платёж"
			}
			add(date, left, a.Currency, accLabel(&a), note)
		}
	}
	return evs, paid
}

// takeSpent finds and removes an expense recorded today of about the given amount.
func takeSpent(spent *[]amountIn, amount int64, cur string) bool {
	i := slices.IndexFunc(*spent, func(s amountIn) bool { return s.currency == cur && closeTo(s.amount, amount) })
	if i < 0 {
		return false
	}
	*spent = slices.Delete(*spent, i, i+1)
	return true
}

func monthOf(t time.Time) time.Time { return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC) }

// dayIn is the given day of the month m; a day missing from a short month is its last day.
func dayIn(m time.Time, day int) time.Time {
	last := m.AddDate(0, 1, -1).Day()
	return time.Date(m.Year(), m.Month(), min(day, last), 0, 0, 0, 0, time.UTC)
}

func (b *Bot) planToday() (now, today time.Time) {
	now = time.Now().In(b.cfg.Location)
	return now, civilDate(now)
}

// showPlan shows the salary settings and the forecast until the end of the next month.
func (b *Bot) showPlan(r *req, prefix string) {
	now, today := b.planToday()
	d := b.planSnapshot(r, today)
	if d.empty() {
		b.show(r, prefix+"📈 <b>Прогноз</b>\n\nУкажите зарплату и дни выплат — бот сам посчитает аванс и зарплату по рабочим дням производственного календаря, учтёт отпуска и отпускные. Добавьте плановые расходы — аренду, подписки, разовые покупки; платежи по кредитам и кредиткам учитываются сами. Бот покажет, сколько денег будет к нужной дате.",
			kb(row(btn("💼 Указать зарплату", "p:s")), row(btn("🧾 Плановые расходы", "p:e"), btn("🏖 Отпуска", "p:v"))))
		return
	}
	until := time.Date(today.Year(), today.Month()+planHorizonMo+1, 0, 0, 0, 0, 0, time.UTC)

	var sb strings.Builder
	sb.WriteString(prefix + "📈 <b>Прогноз</b>\n\n")
	if d.salary != nil {
		sb.WriteString(salaryLine(d) + "\n")
	} else {
		sb.WriteString("💼 Зарплата не указана\n")
	}
	for _, v := range d.vacations {
		if !v.End.Before(today) {
			sb.WriteString("🏖 Отпуск " + vacRange(v, now) + "\n")
		}
	}
	sb.WriteString("\n" + b.forecast(r, d, today, until, now))
	b.show(r, strings.TrimRight(sb.String(), "\n"), kb(
		row(btn("🔮 Сколько будет к дате", "p:d")),
		row(btn("💼 Зарплата", "p:s"), btn("🧾 Расходы", "p:e"), btn("🏖 Отпуска", "p:v")),
		row(btn("🔄 Обновить", "p:m")),
	))
}

// showPlanUntil shows the forecast up to the given date.
func (b *Bot) showPlanUntil(r *req, until time.Time) {
	now, today := b.planToday()
	d := b.planSnapshot(r, today)
	if d.empty() {
		b.showPlan(r, "")
		return
	}
	text := "🔮 <b>Прогноз на " + dayMonth(until, now) + "</b>\n\n" + b.forecast(r, d, today, until, now)
	b.show(r, strings.TrimRight(text, "\n"), kb(row(btn("🔮 Другая дата", "p:d"), btn("« Назад", "p:m"))))
}

// forecast lists the incomes and expenses from today to until with the running total of
// own money in the base currency.
func (b *Bot) forecast(r *req, d planData, today, until, now time.Time) string {
	evs, done := d.events(today, until, now)
	var sb strings.Builder

	ownCurs := sortCurrencies(d.own, d.base)
	ownSum, missing, converted := b.sumIn(r.ctx, d.own, ownCurs, d.base)
	if len(d.own) == 0 {
		converted = true
	}
	in, out := map[string]int64{}, map[string]int64{}
	ownApprox := ""
	if slices.ContainsFunc(ownCurs, func(c string) bool { return c != d.base }) {
		ownApprox = "≈ "
	}
	foreign := ownApprox != ""
	running := converted
	for _, e := range evs {
		if e.amount > 0 {
			in[e.currency] += e.amount
		} else {
			out[e.currency] -= e.amount
		}
		foreign = foreign || e.currency != d.base
		if _, ok := b.rates.Convert(r.ctx, 0, e.currency, d.base); !ok {
			running = false
		}
	}
	approx := ""
	if foreign {
		approx = "≈ "
	}

	// total converts the sums so far per currency at once, so that the last line matches the total below.
	cum := map[string]int64{}
	total := func() int64 {
		sum := ownSum
		for c, v := range cum {
			conv, _ := b.rates.Convert(r.ctx, v, c, d.base)
			sum += conv
		}
		return sum
	}
	var low int64
	var lowDate time.Time
	if len(evs) == 0 {
		sb.WriteString("До " + dayMonth(until, now) + " поступлений и платежей не ожидается.\n")
	} else {
		sb.WriteString("<b>Поступления и платежи</b>\n")
		low = ownSum
		for i, e := range evs {
			shown := i < maxForecastLines
			sign := "➕"
			if e.amount < 0 {
				sign = "➖"
			}
			if shown {
				fmt.Fprintf(&sb, "%s %s — %s · <b>%s</b>", sign, planDate(e.date, now), e.what, money.Format(max(e.amount, -e.amount), e.currency))
			}
			if running {
				cum[e.currency] += e.amount
				t := total()
				if t < low {
					low, lowDate = t, e.date
				}
				if shown {
					warn := ""
					if t < 0 {
						warn = "⚠️ "
					}
					fmt.Fprintf(&sb, " → %s%s%s", warn, approx, money.Format(t, d.base))
				}
			}
			if !shown {
				continue
			}
			sb.WriteString("\n")
			if e.note != "" {
				sb.WriteString("<i>" + e.note + "</i>\n")
			}
		}
		if n := len(evs) - maxForecastLines; n > 0 {
			fmt.Fprintf(&sb, "<i>… и ещё %d — они учтены в итогах ниже.</i>\n", n)
		}
		sb.WriteString("\n")
		if len(in) > 0 {
			fmt.Fprintf(&sb, "➕ Придёт: <b>%s</b>\n", formatTotals(in, d.base))
		}
		if len(out) > 0 {
			fmt.Fprintf(&sb, "➖ Уйдёт: <b>%s</b>\n", formatTotals(out, d.base))
		}
	}
	if done {
		sb.WriteString("<i>Сегодняшние поступления и платежи, которые уже записаны, учтены в балансе.</i>\n")
	}

	if !converted {
		sb.WriteString("\n<i>Курсы валют сейчас недоступны — итог с учётом остатков не посчитан.</i>\n")
		return sb.String()
	}
	fmt.Fprintf(&sb, "\n💼 Сейчас на счетах: %s<b>%s</b>\n", ownApprox, money.Format(ownSum, d.base))
	if running {
		fmt.Fprintf(&sb, "💰 Будет к %s: %s<b>%s</b>\n", dayMonth(until, now), approx, money.Format(total(), d.base))
		if !lowDate.IsZero() && low < total() {
			warn := "📉"
			if low < 0 {
				warn = "⚠️"
			}
			fmt.Fprintf(&sb, "%s Меньше всего — %s: %s<b>%s</b>\n", warn, dayMonth(lowDate, now), approx, money.Format(low, d.base))
		}
	} else if len(evs) > 0 {
		sb.WriteString("<i>Нет курса для части сумм — итог не посчитан.</i>\n")
	}
	if len(missing) > 0 {
		sb.WriteString("<i>без учёта (нет курса): " + strings.Join(missing, ", ") + "</i>\n")
	}
	sb.WriteString("<i>Повседневные траты не учитываются — только плановые расходы. Суммы — оценка: премии, больничные и удержания не учитываются.</i>\n")
	return sb.String()
}

// formatTotals lists per-currency totals with the base currency first: «10 000 ₽, 50 $».
func formatTotals(totals map[string]int64, base string) string {
	var parts []string
	for _, c := range sortCurrencies(totals, base) {
		parts = append(parts, money.Format(totals[c], c))
	}
	return strings.Join(parts, ", ")
}

func salaryLine(d planData) string {
	s := d.salary
	line := fmt.Sprintf("💼 Зарплата <b>%s</b> в месяц на %s\n", money.Format(s.Amount, s.Currency), d.accLabel)
	if s.AdvanceDay > 0 {
		line += fmt.Sprintf("Аванс %d-го, зарплата %d-го", s.AdvanceDay, s.PayDay)
	} else {
		line += fmt.Sprintf("Выплата %d-го, без аванса", s.PayDay)
	}
	return line + " (в выходной — накануне)"
}

// planDate formats a payment date with the weekday: «5 декабря, пт» or «сегодня».
func planDate(t, now time.Time) string {
	if rel := relativeDay(t, now); rel != "" {
		return rel
	}
	return dayMonth(t, now) + ", " + weekdayShort[t.Weekday()]
}

func paymentWhat(p income.Payment, now time.Time) string {
	switch p.Kind {
	case income.Advance:
		return "аванс за " + monthName(p.Period, now)
	case income.Salary:
		return "зарплата за " + monthName(p.Period, now)
	}
	return fmt.Sprintf("отпускные за %d дн.", p.Days)
}

// paymentNote explains a payment that is smaller than usual because of a vacation.
func paymentNote(p income.Payment) string {
	if p.Kind == income.VacationPay || p.Worked == p.Full {
		return ""
	}
	half := "за месяц"
	if p.Full != p.Total {
		half = "в 1-й половине месяца"
		if p.Kind == income.Salary {
			half = "во 2-й половине месяца"
		}
	}
	return fmt.Sprintf("отработано %d из %d раб. дн. %s", p.Worked, p.Full, half)
}

// monthName is the month in lowercase, with the year if it differs from now.
func monthName(m, now time.Time) string {
	name := strings.ToLower(monthNames[m.Month()-1])
	if m.Year() != now.Year() {
		name += " " + strconv.Itoa(m.Year())
	}
	return name
}

// vacRange formats a vacation: «1–14 декабря» or «28 декабря – 11 января 2027».
func vacRange(v storage.Vacation, now time.Time) string {
	if v.Start.Year() == v.End.Year() && v.Start.Month() == v.End.Month() {
		return fmt.Sprintf("%d–%s", v.Start.Day(), dayMonth(v.End, now))
	}
	return dayMonth(v.Start, now) + " – " + dayMonth(v.End, now)
}

// --- callbacks ---

func (b *Bot) cbPlan(r *req, s *session, p []string) {
	switch arg(p, 0) {
	case "m":
		s.cancelInput()
		b.showPlan(r, "")

	case "s":
		s.cancelInput()
		b.askSalaryAccount(r)

	case "sa":
		id := argInt(p, 1)
		var acc storage.Account
		b.store.View(r.uid, func(u *storage.User) {
			if a := u.ActiveAccount(id); a != nil {
				acc = *a
			}
		})
		if acc.ID == 0 || acc.Kind.IsDebt() {
			b.fail(r, errAccountGone)
			return
		}
		s.reset()
		s.plan = &planDraft{accountID: id, currency: acc.Currency}
		s.step = stepSalAmount
		b.show(r, fmt.Sprintf("💼 Сколько вы получаете в месяц на руки? Введите сумму в %s.\n<i>Это вся зарплата за полностью отработанный месяц после налога — бот сам поделит её на аванс и зарплату по рабочим дням.</i>",
			currencyLabel(acc.Currency)), kb(row(btn("❌ Отмена", "p:m"))))

	case "na":
		if s.plan == nil || s.step != stepSalAdvance {
			b.stale(r)
			return
		}
		s.plan.advanceDay = 0
		b.askSalaryDay(r, s)

	case "sd":
		s.cancelInput()
		if err := b.store.Update(r.uid, func(u *storage.User) error {
			u.Salary = nil
			return nil
		}); err != nil {
			b.fail(r, err)
			return
		}
		r.toast = "Зарплата удалена"
		b.showPlan(r, "")

	case "v":
		s.cancelInput()
		b.showVacations(r, "")

	case "va":
		s.reset()
		n := 0
		_, today := b.planToday()
		b.store.View(r.uid, func(u *storage.User) {
			for _, v := range u.Vacations {
				if !v.End.Before(today) {
					n++
				}
			}
		})
		if n >= maxVacations {
			b.show(r, fmt.Sprintf("Можно запланировать не больше %d отпусков.", maxVacations), kb(row(btn("« Назад", "p:v"))))
			return
		}
		s.plan = &planDraft{}
		s.step = stepVacStart
		b.show(r, "🏖 С какого числа отпуск? Например <code>1.12</code> или <code>1.12.2026</code>.", kb(row(btn("❌ Отмена", "p:v"))))

	case "vd":
		s.cancelInput()
		id := argInt(p, 1)
		if err := b.store.Update(r.uid, func(u *storage.User) error {
			if !u.DeleteVacation(id) {
				return userError("Отпуск уже удалён.")
			}
			return nil
		}); err != nil {
			b.fail(r, err)
			return
		}
		r.toast = "Отпуск удалён"
		b.showVacations(r, "")

	case "e", "ea", "ed":
		b.cbPlannedExpense(r, s, p)

	case "d":
		s.reset()
		s.step = stepPlanDate
		b.show(r, "🔮 На какую дату посчитать? Например <code>31</code>, <code>15.01</code> или <code>15.01.2027</code>.",
			kb(row(btn("« Назад", "p:m"))))
	}
}

func (b *Bot) askSalaryAccount(r *req) {
	k := kb()
	hasSalary := false
	b.store.View(r.uid, func(u *storage.User) {
		hasSalary = u.Salary != nil
		bal := u.Balances()
		for _, a := range u.ActiveAccounts() {
			if !a.Kind.IsDebt() {
				k.Add(btn(accButtonLabel(a, bal[a.ID]), "p:sa:"+strconv.FormatInt(a.ID, 10)))
			}
		}
	})
	if len(k.InlineKeyboard) == 0 {
		b.show(r, "💼 Сначала добавьте счёт, на который приходит зарплата.", kb(row(btn("➕ Добавить счёт", "a:new"))))
		return
	}
	if hasSalary {
		k.Add(btn("🗑 Удалить зарплату", "p:sd"))
	}
	k.Add(btn("« Назад", "p:m"))
	b.show(r, "💼 На какой счёт приходит зарплата?", k)
}

func (b *Bot) askSalaryDay(r *req, s *session) {
	s.step = stepSalPayDay
	hint := "Если день раньше 28-го, это выплата за прошлый месяц."
	if s.plan.advanceDay > 0 {
		hint = "Это выплата за вторую половину месяца (16-е – конец). Если день раньше 28-го — за прошлый месяц."
	}
	b.show(r, "💼 Какого числа приходит зарплата? Введите день месяца, например <code>5</code>.\n<i>"+hint+"</i>",
		kb(row(btn("❌ Отмена", "p:m"))))
}

func (b *Bot) showVacations(r *req, prefix string) {
	now, today := b.planToday()
	var sal *storage.Salary
	var vacs []storage.Vacation
	b.store.View(r.uid, func(u *storage.User) {
		if u.Salary != nil {
			s := *u.Salary
			sal = &s
		}
		for _, v := range u.Vacations {
			if !v.End.Before(today) {
				vacs = append(vacs, v)
			}
		}
	})
	var sb strings.Builder
	sb.WriteString(prefix + "🏖 <b>Отпуска</b>\n")
	k := kb()
	if len(vacs) == 0 {
		sb.WriteString("\nЗапланированных отпусков нет.\n")
	}
	for _, v := range vacs {
		days := income.PaidDays(v)
		fmt.Fprintf(&sb, "\n<b>%s</b> · %d дн.", vacRange(v, now), days)
		if total := int(v.End.Sub(v.Start).Hours()/24) + 1; total != days {
			fmt.Fprintf(&sb, " (+%d праздн.)", total-days)
		}
		sb.WriteString("\n")
		if sal != nil {
			fmt.Fprintf(&sb, "Отпускные ≈ <b>%s</b>, придут %s\n",
				money.Format(income.VacationPayAmount(*sal, v), sal.Currency), dateLabel(income.VacationPayDate(v), now))
		}
		k.Add(btn("✖ "+vacRange(v, now), "p:vd:"+strconv.FormatInt(v.ID, 10)))
	}
	sb.WriteString("\n<i>Дни отпуска не оплачиваются как рабочие — аванс и зарплата за эти месяцы будут меньше, зато за 3 дня до отпуска придут отпускные (≈ зарплата / 29,3 × дни отпуска). Праздники в отпуск не входят и продлевают его.</i>")
	if len(vacs) > 0 {
		sb.WriteString("\n<i>Нажмите на отпуск, чтобы удалить его.</i>")
	}
	k.Add(btn("➕ Добавить отпуск", "p:va"), btn("« Назад", "p:m"))
	b.show(r, sb.String(), k)
}

// --- text input ---

func (b *Bot) inputPlan(r *req, s *session, text string) {
	if s.plan == nil && s.step != stepPlanDate {
		s.reset()
		return
	}
	cancel := kb(row(btn("❌ Отмена", "p:m")))
	now, today := b.planToday()

	switch s.step {
	case stepSalAmount:
		v, err := money.Parse(text)
		if err != nil || v <= 0 {
			b.send(r, "Не понял сумму. Пример: <code>150000</code>", cancel)
			return
		}
		s.plan.amount = v
		s.step = stepSalAdvance
		b.show(r, "💼 Какого числа приходит аванс? Введите день месяца, например <code>20</code>.\n<i>Аванс — это выплата за первую половину месяца (1–15 число), он считается по отработанным в ней дням.</i>",
			kb(row(btn("Без аванса", "p:na"), btn("❌ Отмена", "p:m"))))

	case stepSalAdvance, stepSalPayDay:
		d, ok := parsePayDay(text)
		if !ok {
			b.send(r, "Введите число от 1 до 31, например <code>20</code>", cancel)
			return
		}
		if s.step == stepSalAdvance {
			s.plan.advanceDay = d
			b.askSalaryDay(r, s)
			return
		}
		pd := *s.plan
		err := b.store.Update(r.uid, func(u *storage.User) error {
			if a := u.ActiveAccount(pd.accountID); a == nil || a.Kind.IsDebt() {
				return errAccountGone
			}
			u.Salary = &storage.Salary{AccountID: pd.accountID, Currency: pd.currency, Amount: pd.amount,
				AdvanceDay: pd.advanceDay, PayDay: d}
			return nil
		})
		s.reset()
		if err != nil {
			b.fail(r, err)
			return
		}
		b.showPlan(r, "✅ Зарплата сохранена.\n\n")

	case stepVacStart:
		d, ok := parseDate(text, today)
		if !ok || d.Before(today.AddDate(0, 0, -maxVacDays)) {
			b.send(r, "Не понял дату. Пример: <code>1.12</code> или <code>1.12.2026</code>", kb(row(btn("❌ Отмена", "p:v"))))
			return
		}
		s.plan.vacStart = d
		s.step = stepVacEnd
		b.show(r, fmt.Sprintf("🏖 Отпуск с %s. По какое число включительно? Введите дату, например <code>14.12</code>, или количество дней — <code>14</code>.\n<i>Праздники в количество дней не входят.</i>",
			dayMonth(d, now)), kb(row(btn("❌ Отмена", "p:v"))))

	case stepVacEnd:
		start := s.plan.vacStart
		end, ok := parseVacEnd(text, start)
		if !ok {
			b.send(r, "Не понял. Введите дату окончания, например <code>14.12</code>, или количество дней, например <code>14</code>.", kb(row(btn("❌ Отмена", "p:v"))))
			return
		}
		err := b.store.Update(r.uid, func(u *storage.User) error {
			for _, v := range u.Vacations {
				if !start.After(v.End) && !end.Before(v.Start) {
					return userError("Этот отпуск пересекается с уже запланированным " + vacRange(v, now) + ".")
				}
			}
			// Vacations that ended long ago no longer affect any forecast.
			u.Vacations = slices.DeleteFunc(u.Vacations, func(v storage.Vacation) bool {
				return v.End.Before(today.AddDate(-1, 0, 0))
			})
			u.AddVacation(start, end)
			return nil
		})
		s.reset()
		if err != nil {
			b.fail(r, err)
			return
		}
		b.showVacations(r, "✅ Отпуск добавлен.\n\n")

	case stepPlanDate:
		d, ok := parseDate(text, today)
		if !ok || d.Before(today) || d.After(today.AddDate(maxPlanYears, 0, 0)) {
			b.send(r, fmt.Sprintf("Введите дату не раньше сегодняшней и не дальше %d лет, например <code>15.01</code>.", maxPlanYears),
				kb(row(btn("« Назад", "p:m"))))
			return
		}
		s.reset()
		b.showPlanUntil(r, d)
	}
}

// parseVacEnd accepts the end date of a vacation starting at start, or its length in
// days without holidays: «14» means 14 days, during which holidays extend the vacation.
func parseVacEnd(text string, start time.Time) (time.Time, bool) {
	text = strings.TrimSpace(text)
	text = strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(text, "дн."), "дн"))
	if n, err := strconv.Atoi(text); err == nil {
		if n < 1 || n > maxVacDays {
			return time.Time{}, false
		}
		end := start
		for paid := 0; ; end = end.AddDate(0, 0, 1) {
			if !workcal.IsHoliday(end) {
				paid++
			}
			if paid == n {
				return end, true
			}
		}
	}
	end, ok := parseDate(text, start)
	if !ok || end.Before(start) || end.After(start.AddDate(0, 0, maxVacDays-1)) {
		return time.Time{}, false
	}
	return end, true
}
