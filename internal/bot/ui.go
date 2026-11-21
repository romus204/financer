package bot

import (
	"errors"
	"fmt"
	"html"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"financer/internal/money"
	"financer/internal/storage"
	"financer/internal/tg"
)

const (
	btnExpense  = "➖ Расход"
	btnIncome   = "➕ Доход"
	btnTransfer = "🔁 Перевод"
	btnBalance  = "💼 Баланс"
	btnHistory  = "📜 История"
	btnReport   = "📊 Отчёт"
	btnAccounts = "🏦 Счета"
	btnPlan     = "📈 Прогноз"
	btnSettings = "⚙️ Настройки"
)

var mainKeyboard = &tg.ReplyKeyboard{
	Keyboard: [][]tg.KeyboardButton{
		{{Text: btnExpense}, {Text: btnIncome}, {Text: btnTransfer}},
		{{Text: btnBalance}, {Text: btnHistory}, {Text: btnReport}},
		{{Text: btnAccounts}, {Text: btnPlan}, {Text: btnSettings}},
	},
	ResizeKeyboard:        true,
	IsPersistent:          true,
	InputFieldPlaceholder: "350 кофе · +5000 зарплата",
}

var popularCurrencies = []string{"RUB", "USD", "EUR", "KZT", "GBP", "CNY", "TRY", "GEL", "AMD", "BYN", "AED", "THB"}

var monthNames = [...]string{"Январь", "Февраль", "Март", "Апрель", "Май", "Июнь",
	"Июль", "Август", "Сентябрь", "Октябрь", "Ноябрь", "Декабрь"}

var monthGenitive = [...]string{"января", "февраля", "марта", "апреля", "мая", "июня",
	"июля", "августа", "сентября", "октября", "ноября", "декабря"}

// --- sending ---

func (b *Bot) send(r *req, text string, k *tg.InlineKeyboard) int {
	var markup any
	if k != nil {
		markup = k
	}
	m, err := b.api.SendMessage(r.ctx, r.chatID, text, markup)
	if err != nil {
		slog.Error("sendMessage", "err", err)
		return 0
	}
	return m.MessageID
}

// sendMenu sends a message with the main menu (reply keyboard).
func (b *Bot) sendMenu(r *req, text string) {
	if _, err := b.api.SendMessage(r.ctx, r.chatID, text, mainKeyboard); err != nil {
		slog.Error("sendMessage", "err", err)
	}
}

// show edits the current message (when triggered by a button) or sends a new one.
func (b *Bot) show(r *req, text string, k *tg.InlineKeyboard) int {
	if r.msgID != 0 {
		err := b.api.EditMessageText(r.ctx, r.chatID, r.msgID, text, k)
		if err == nil {
			return r.msgID
		}
		slog.Warn("editMessageText, отправляю новое сообщение", "err", err)
	}
	return b.send(r, text, k)
}

func (b *Bot) fail(r *req, err error) {
	var ue userError
	if errors.As(err, &ue) {
		b.show(r, "⚠️ "+string(ue), nil)
		return
	}
	slog.Error("ошибка обработки", "user", r.uid, "err", err)
	b.show(r, "⚠️ Не удалось сохранить данные. Попробуйте ещё раз.", nil)
}

func (b *Bot) stale(r *req) {
	r.toast = string(errStale)
	b.show(r, "⌛ "+string(errStale), nil)
}

// --- keyboards ---

func btn(text, data string) tg.InlineButton {
	return tg.InlineButton{Text: text, CallbackData: data}
}

func row(btns ...tg.InlineButton) []tg.InlineButton { return btns }

func kb(rows ...[]tg.InlineButton) *tg.InlineKeyboard {
	k := &tg.InlineKeyboard{InlineKeyboard: [][]tg.InlineButton{}}
	for _, r := range rows {
		k.Add(r...)
	}
	return k
}

func grid(btns []tg.InlineButton, perRow int) [][]tg.InlineButton {
	var rows [][]tg.InlineButton
	for len(btns) > 0 {
		n := min(perRow, len(btns))
		rows = append(rows, btns[:n])
		btns = btns[n:]
	}
	return rows
}

func currencyButtons(codes []string, prefix string) [][]tg.InlineButton {
	btns := make([]tg.InlineButton, 0, len(codes))
	for _, c := range codes {
		btns = append(btns, btn(currencyLabel(c), prefix+":"+c))
	}
	return grid(btns, 4)
}

func currencyLabel(code string) string {
	if sym := money.Symbol(code); sym != code {
		return sym + " " + code
	}
	return code
}

// --- formatting ---

func esc(s string) string { return html.EscapeString(s) }

func kindIcon(k storage.AccountKind) string {
	switch k {
	case storage.KindCash:
		return "💵"
	case storage.KindCredit:
		return "💸"
	case storage.KindLoan:
		return "🧾"
	}
	return "💳"
}

func kindName(k storage.AccountKind) string {
	switch k {
	case storage.KindCash:
		return "Наличные"
	case storage.KindCredit:
		return "Кредитная карта"
	case storage.KindLoan:
		return "Кредит"
	}
	return "Карта / счёт"
}

func accLabel(a *storage.Account) string { return kindIcon(a.Kind) + " " + esc(a.Name) }

func accButtonLabel(a *storage.Account, balance int64) string {
	return kindIcon(a.Kind) + " " + a.Name + " · " + money.Format(balance, a.Currency)
}

// accRef is the account label for a transaction (the account may have been archived).
func accRef(u *storage.User, id int64) (label, currency string) {
	if a := u.Account(id); a != nil {
		return accLabel(a), a.Currency
	}
	return "❓ удалённый счёт", "???"
}

// cleanText collapses whitespace and checks the length.
func cleanText(s string, maxRunes int) (string, bool) {
	s = strings.Join(strings.Fields(s), " ")
	n := utf8.RuneCountInString(s)
	return s, n > 0 && n <= maxRunes
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// paymentLine describes the monthly payment of a credit card or loan; empty if it isn't set.
func paymentLine(a *storage.Account, now time.Time) string {
	var parts []string
	if a.PaymentAmount > 0 {
		parts = append(parts, "<b>"+money.Format(a.PaymentAmount, a.Currency)+"</b>")
	}
	if next, ok := a.NextPayment(now); ok {
		parts = append(parts, fmt.Sprintf("%d-го числа, ближайший — %s", a.PaymentDay, paymentDate(next, now)))
	} else if a.PaymentAmount > 0 {
		parts = append(parts, "в месяц")
	}
	if len(parts) == 0 {
		return ""
	}
	return "📅 Платёж: " + strings.Join(parts, " · ")
}

// paymentDate formats an upcoming date: «сегодня», «завтра» or «15 ноября».
func paymentDate(t, now time.Time) string {
	if rel := relativeDay(t, now); rel != "" {
		return rel
	}
	return dayMonth(t, now)
}

// dateLabel formats a date with a hint for the nearest days: «15 ноября (завтра)».
func dateLabel(t, now time.Time) string {
	if rel := relativeDay(t, now); rel != "" {
		return dayMonth(t, now) + " (" + rel + ")"
	}
	return dayMonth(t, now)
}

func relativeDay(t, now time.Time) string {
	switch t.Format("2006-01-02") {
	case now.Format("2006-01-02"):
		return "сегодня"
	case now.AddDate(0, 0, 1).Format("2006-01-02"):
		return "завтра"
	}
	return ""
}

// dayMonth formats «15 ноября», adding the year if it differs from the current one.
func dayMonth(t, now time.Time) string {
	if t.Year() != now.Year() {
		return fmt.Sprintf("%d %s %d", t.Day(), monthGenitive[t.Month()-1], t.Year())
	}
	return fmt.Sprintf("%d %s", t.Day(), monthGenitive[t.Month()-1])
}

// civilDate is the calendar date of t as midnight UTC, the way dates are stored.
func civilDate(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// statementLines describes the minimum payment and the grace period of a credit card.
// paid is the money put on the card since the minimum payment was entered.
func statementLines(a *storage.Account, bal, paid int64, now time.Time) string {
	today := civilDate(now)
	var lines []string
	if a.MinPayment > 0 {
		line := fmt.Sprintf("🧾 Мин. платёж: <b>%s</b>", money.Format(a.MinPayment, a.Currency))
		if !a.MinPaymentDue.IsZero() {
			line += " до " + dateLabel(a.MinPaymentDue, now)
		}
		left := minPaymentLeft(a, bal, paid)
		switch {
		case left <= 0:
			line += " · ✅ внесён"
		case !a.MinPaymentDue.IsZero() && a.MinPaymentDue.Before(today):
			line += " · ⚠️ просрочен, осталось " + money.Format(left, a.Currency)
		case paid > 0:
			line += " · осталось " + money.Format(left, a.Currency)
		}
		lines = append(lines, line)
	}
	if !a.RepayBy.IsZero() {
		switch {
		case bal >= 0:
			lines = append(lines, "⏳ Льготный период до "+dateLabel(a.RepayBy, now)+" · ✅ долг погашен")
		case a.RepayBy.Before(today):
			lines = append(lines, "⚠️ Льготный период закончился "+dayMonth(a.RepayBy, now)+" — могут начисляться проценты")
		default:
			lines = append(lines, "⏳ Погасить весь долг до "+dateLabel(a.RepayBy, now))
		}
	}
	return strings.Join(lines, "\n")
}

// minPaymentLeft is how much of the minimum payment is still to be paid; it never
// exceeds the debt itself.
func minPaymentLeft(a *storage.Account, bal, paid int64) int64 {
	return max(0, min(a.MinPayment-paid, -bal))
}

func dayTitle(t, now time.Time) string {
	y1, m1, d1 := t.Date()
	y2, m2, d2 := now.Date()
	switch {
	case y1 == y2 && m1 == m2 && d1 == d2:
		return "Сегодня"
	case now.AddDate(0, 0, -1).Format("2006-01-02") == t.Format("2006-01-02"):
		return "Вчера"
	case y1 == y2:
		return fmt.Sprintf("%d %s", d1, monthGenitive[m1-1])
	default:
		return fmt.Sprintf("%d %s %d", d1, monthGenitive[m1-1], y1)
	}
}

// describeTx returns a detailed description of a transaction.
func describeTx(u *storage.User, t *storage.Transaction) string {
	var sb strings.Builder
	from, cur := accRef(u, t.AccountID)
	switch t.Type {
	case storage.TxExpense:
		fmt.Fprintf(&sb, "➖ <b>Расход: %s</b>\n%s\n%s", money.Format(t.Amount, cur), catLabel(t.Category), from)
	case storage.TxIncome:
		fmt.Fprintf(&sb, "➕ <b>Доход: %s</b>\n%s\n%s", money.Format(t.Amount, cur), catLabel(t.Category), from)
	case storage.TxTransfer:
		to, toCur := accRef(u, t.ToAccountID)
		fmt.Fprintf(&sb, "🔁 <b>Перевод: %s</b>\n%s → %s", money.Format(t.Amount, cur), from, to)
		if toCur != cur {
			fmt.Fprintf(&sb, "\nЗачислено: <b>%s</b>", money.Format(t.ToAmount, toCur))
			if t.Amount > 0 && t.ToAmount > 0 {
				fmt.Fprintf(&sb, "\nКурс: %s", exchangeRate(t.Amount, cur, t.ToAmount, toCur))
			}
			if loss, ok := t.ExchangeLoss(); ok && t.Amount > 0 {
				fmt.Fprintf(&sb, "\nРыночный курс: %s", exchangeRate(t.Amount, cur, t.MarketToAmount, toCur))
				sb.WriteString("\n" + lossLine(loss, toCur, float64(loss)/float64(t.MarketToAmount)))
			}
		}
	case storage.TxAdjust:
		fmt.Fprintf(&sb, "🎯 <b>Корректировка: %s</b>\n%s", money.FormatSigned(t.Amount, cur), from)
	}
	if t.Note != "" {
		fmt.Fprintf(&sb, "\n📝 %s", esc(t.Note))
	}
	return sb.String()
}

// exchangeRate shows the rate in its "natural" direction: 1 USD = 95,5 ₽.
func exchangeRate(a int64, aCur string, b int64, bCur string) string {
	if a < b {
		a, aCur, b, bCur = b, bCur, a, aCur
	}
	x := float64(a) / float64(b)
	prec := 4
	if x >= 100 {
		prec = 2
	}
	s := strconv.FormatFloat(x, 'f', prec, 64)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	return fmt.Sprintf("1 %s = %s %s", money.Symbol(bCur), strings.Replace(s, ".", ",", 1), money.Symbol(aCur))
}

// lossLine describes the difference from the market rate: «📉 Потеря на обмене: 5 $ (1,2 %)».
func lossLine(loss int64, cur string, share float64) string {
	switch {
	case loss > 0:
		return fmt.Sprintf("📉 Потеря на обмене: <b>%s</b> (%s)", money.Format(loss, cur), percent(share))
	case loss < 0:
		return fmt.Sprintf("📈 Выгода на обмене: <b>%s</b> (%s)", money.Format(-loss, cur), percent(-share))
	default:
		return "✅ Обмен по рыночному курсу"
	}
}

// percent formats a share with one decimal: 0.0123 → «1,2 %».
func percent(share float64) string {
	s := strconv.FormatFloat(share*100, 'f', 1, 64)
	s = strings.TrimSuffix(s, ".0")
	return strings.Replace(s, ".", ",", 1) + "\u00a0%"
}

func catLabel(c string) string {
	if c == "" {
		return "🏷 Без категории"
	}
	return esc(c)
}

// txLine is a one-line description for the history view.
func txLine(u *storage.User, t *storage.Transaction, loc *time.Location) string {
	tm := t.CreatedAt.In(loc).Format("15:04")
	from, cur := accRef(u, t.AccountID)
	var s string
	switch t.Type {
	case storage.TxExpense:
		s = fmt.Sprintf("%s ➖ <b>%s</b> · %s · %s", tm, money.Format(t.Amount, cur), catLabel(t.Category), from)
	case storage.TxIncome:
		s = fmt.Sprintf("%s ➕ <b>%s</b> · %s · %s", tm, money.Format(t.Amount, cur), catLabel(t.Category), from)
	case storage.TxTransfer:
		to, toCur := accRef(u, t.ToAccountID)
		s = fmt.Sprintf("%s 🔁 <b>%s</b> %s → %s", tm, money.Format(t.Amount, cur), from, to)
		if toCur != cur {
			s += " (" + money.Format(t.ToAmount, toCur) + ")"
		}
	case storage.TxAdjust:
		s = fmt.Sprintf("%s 🎯 <b>%s</b> · %s", tm, money.FormatSigned(t.Amount, cur), from)
	}
	if t.Note != "" {
		s += " · <i>" + esc(truncate(t.Note, 40)) + "</i>"
	}
	return s
}

// balancesOf returns "account: balance" lines for the accounts affected by a transaction.
func balancesOf(u *storage.User, ids ...int64) string {
	bal := u.Balances()
	var lines []string
	for _, id := range ids {
		if a := u.ActiveAccount(id); a != nil {
			lines = append(lines, fmt.Sprintf("%s: <b>%s</b>", accLabel(a), money.Format(bal[id], a.Currency)))
		}
	}
	return strings.Join(lines, "\n")
}

// screen is a message text together with its inline keyboard.
type screen struct {
	text string
	kb   *tg.InlineKeyboard
}

func (b *Bot) showScreen(r *req, sc screen) int { return b.show(r, sc.text, sc.kb) }
func (b *Bot) sendScreen(r *req, sc screen) int { return b.send(r, sc.text, sc.kb) }
