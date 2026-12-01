package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"financer/internal/money"
	"financer/internal/rates"
	"financer/internal/storage"
	"financer/internal/tg"
)

const (
	testToken = "TEST:TOKEN"
	testUser  = int64(100)
)

type call struct {
	Method string
	Body   map[string]any
}

func (c call) text() string { s, _ := c.Body["text"].(string); return s }

// buttons returns all callback_data values of the call's inline keyboard.
func (c call) buttons() []string {
	var res []string
	rm, _ := c.Body["reply_markup"].(map[string]any)
	rows, _ := rm["inline_keyboard"].([]any)
	for _, r := range rows {
		for _, b := range r.([]any) {
			if d, ok := b.(map[string]any)["callback_data"].(string); ok {
				res = append(res, d)
			}
		}
	}
	return res
}

func (c call) hasButton(data string) bool {
	for _, d := range c.buttons() {
		if d == data {
			return true
		}
	}
	return false
}

type fakeTG struct {
	mu     sync.Mutex
	calls  []call
	nextID int
	// failEdit makes editMessageText return an API error.
	failEdit bool
	// files are served by getFile and the file download endpoint, keyed by file_id.
	files map[string][]byte
	// docs are the files sent with sendDocument.
	docs [][]byte
}

func (f *fakeTG) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if id, ok := strings.CutPrefix(r.URL.Path, "/file/bot"+testToken+"/"); ok {
		f.mu.Lock()
		data, found := f.files[id]
		f.mu.Unlock()
		if !found {
			http.NotFound(w, r)
			return
		}
		w.Write(data)
		return
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		if file, _, err := r.FormFile("document"); err == nil {
			data, _ := io.ReadAll(file)
			f.mu.Lock()
			f.docs = append(f.docs, data)
			f.mu.Unlock()
		}
	}
	prefix := "/bot" + testToken + "/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		http.Error(w, "bad path "+r.URL.Path, 404)
		return
	}
	method := strings.TrimPrefix(r.URL.Path, prefix)
	raw, _ := io.ReadAll(r.Body)
	body := map[string]any{}
	_ = json.Unmarshal(raw, &body)

	f.mu.Lock()
	f.calls = append(f.calls, call{method, body})
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	switch method {
	case "sendMessage":
		f.mu.Lock()
		f.nextID++
		id := f.nextID
		f.mu.Unlock()
		fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d,"chat":{"id":%v,"type":"private"}}}`, id, body["chat_id"])
	case "getFile":
		fmt.Fprintf(w, `{"ok":true,"result":{"file_id":%[1]q,"file_path":%[1]q}}`, body["file_id"])
	case "editMessageText":
		if f.failEdit {
			fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: message to edit not found"}`)
			return
		}
		fmt.Fprint(w, `{"ok":true,"result":true}`)
	default:
		fmt.Fprint(w, `{"ok":true,"result":true}`)
	}
}

func (f *fakeTG) byMethod(m string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var res []call
	for _, c := range f.calls {
		if c.Method == m {
			res = append(res, c)
		}
	}
	return res
}

func (f *fakeTG) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.calls) }

// last returns the most recent send/edit call (the visible bot reaction).
func (f *fakeTG) last(t *testing.T) call {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.calls) - 1; i >= 0; i-- {
		if m := f.calls[i].Method; m == "sendMessage" || m == "editMessageText" {
			return f.calls[i]
		}
	}
	t.Fatal("no messages recorded")
	return call{}
}

func (f *fakeTG) lastToast(t *testing.T) string {
	t.Helper()
	cs := f.byMethod("answerCallbackQuery")
	if len(cs) == 0 {
		t.Fatal("no answerCallbackQuery recorded")
	}
	s, _ := cs[len(cs)-1].Body["text"].(string)
	return s
}

// lastSentID is the message_id of the latest sendMessage.
func (f *fakeTG) lastSentID() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nextID
}

type harness struct {
	t     *testing.T
	b     *Bot
	tg    *fakeTG
	ctx   context.Context
	upd   int64
	cbSeq int
}

func newHarness(t *testing.T, ratesURL string) *harness {
	t.Helper()
	f := &fakeTG{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	store, err := storage.Open(filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	b := New(tg.NewWithURL(testToken, srv.URL+"/bot"), store, rates.New(ratesURL), Config{
		AllowedUsers: map[int64]bool{testUser: true},
		Location:     time.UTC,
	})
	return &harness{t: t, b: b, tg: f, ctx: context.Background()}
}

func ratesServer(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"result":"success","rates":{"USD":1,"RUB":90,"EUR":0.9}}`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func (h *harness) say(uid int64, text string) {
	h.upd++
	h.b.handleUpdate(h.ctx, tg.Update{UpdateID: h.upd, Message: &tg.Message{
		MessageID: int(h.upd), From: &tg.User{ID: uid}, Chat: tg.Chat{ID: uid, Type: "private"}, Text: text,
	}})
}

func (h *harness) type_(text string) { h.say(testUser, text) }

func (h *harness) pressAs(uid int64, msgID int, data string) {
	h.upd++
	h.cbSeq++
	h.b.handleUpdate(h.ctx, tg.Update{UpdateID: h.upd, CallbackQuery: &tg.CallbackQuery{
		ID: "cb" + strconv.Itoa(h.cbSeq), From: tg.User{ID: uid}, Data: data,
		Message: &tg.Message{MessageID: msgID, Chat: tg.Chat{ID: uid, Type: "private"}},
	}})
}

func (h *harness) press(msgID int, data string) { h.pressAs(testUser, msgID, data) }

// pressLast presses a button on the most recently sent message.
func (h *harness) pressLast(data string) { h.press(h.tg.lastSentID(), data) }

func (h *harness) addAccount(name string, kind storage.AccountKind, cur string, balance int64) int64 {
	h.t.Helper()
	var id int64
	err := h.b.store.Update(testUser, func(u *storage.User) error {
		a := u.AddAccount(name, kind, cur, time.Now())
		id = a.ID
		if balance != 0 {
			u.AddTransaction(storage.Transaction{Type: storage.TxAdjust, AccountID: a.ID, Amount: balance}, time.Now())
		}
		return nil
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return id
}

func (h *harness) balance(id int64) (v int64) {
	h.b.store.View(testUser, func(u *storage.User) { v = u.Balance(id) })
	return
}

func (h *harness) txs() (res []storage.Transaction) {
	h.b.store.View(testUser, func(u *storage.User) {
		for _, t := range u.Transactions {
			res = append(res, *t)
		}
	})
	return
}

// btnWithPrefix finds the callback data starting with prefix on the latest bot message.
func (h *harness) btnWithPrefix(prefix string) string {
	h.t.Helper()
	for _, d := range h.tg.last(h.t).buttons() {
		if strings.HasPrefix(d, prefix) {
			return d
		}
	}
	h.t.Fatalf("no button with prefix %q in %v", prefix, h.tg.last(h.t).buttons())
	return ""
}

// cat returns the category callback data for index idx on the latest draft.
func (h *harness) cat(idx int) string { return h.btnWithPrefix("d:c:" + strconv.Itoa(idx) + ":") }

func (h *harness) user(f func(u *storage.User)) { h.b.store.View(testUser, f) }

func contains(t *testing.T, got, want string) {
	t.Helper()
	if !strings.Contains(got, want) {
		t.Errorf("text %q does not contain %q", got, want)
	}
}

// --- scenarios ---

func TestUnauthorizedUserGetsTheirID(t *testing.T) {
	h := newHarness(t, "")
	h.say(555, "/start")
	msgs := h.tg.byMethod("sendMessage")
	if len(msgs) != 1 {
		t.Fatalf("sendMessage calls = %d, want 1", len(msgs))
	}
	contains(t, msgs[0].text(), "555")
	contains(t, msgs[0].text(), "ALLOWED_USER_IDS")
	h.user(func(u *storage.User) {})
	h.say(555, "350 кофе")
	if got := len(h.txs()); got != 0 {
		t.Errorf("unauthorized user created %d transactions", got)
	}
}

func TestUnauthorizedCallbackRejected(t *testing.T) {
	h := newHarness(t, "")
	h.pressAs(555, 1, "a:new")
	if got := h.tg.lastToast(t); !strings.Contains(got, "Доступ закрыт") {
		t.Errorf("toast = %q", got)
	}
	if n := len(h.tg.byMethod("editMessageText")) + len(h.tg.byMethod("sendMessage")); n != 0 {
		t.Errorf("unexpected messages: %d", n)
	}
}

func TestGroupChatsAreIgnored(t *testing.T) {
	h := newHarness(t, "")
	h.b.handleUpdate(h.ctx, tg.Update{Message: &tg.Message{
		From: &tg.User{ID: testUser}, Chat: tg.Chat{ID: -1, Type: "group"}, Text: "/start",
	}})
	if h.tg.count() != 0 {
		t.Errorf("bot reacted in a group chat: %d calls", h.tg.count())
	}
}

func TestStartWithoutAccountsOffersAddAccount(t *testing.T) {
	h := newHarness(t, "")
	h.type_("/start")
	msgs := h.tg.byMethod("sendMessage")
	if len(msgs) != 2 {
		t.Fatalf("sendMessage calls = %d, want 2 (menu + add account)", len(msgs))
	}
	if _, ok := msgs[0].Body["reply_markup"].(map[string]any)["keyboard"]; !ok {
		t.Error("first message must carry the reply keyboard")
	}
	if !msgs[1].hasButton("a:new") {
		t.Errorf("second message buttons = %v", msgs[1].buttons())
	}
}

func TestStartWithAccountShowsBalance(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Тинькофф", storage.KindBank, "RUB", 123450)
	h.type_("/start")
	last := h.tg.last(t)
	contains(t, last.text(), "Баланс")
	contains(t, last.text(), "Тинькофф")
	contains(t, last.text(), money.Format(123450, "RUB"))
}

func TestAddCashAccountViaCallbacks(t *testing.T) {
	h := newHarness(t, "")
	h.press(1, "a:new")
	if last := h.tg.last(t); !last.hasButton("a:k:cash") || !last.hasButton("a:k:bank") {
		t.Errorf("kind buttons = %v", last.buttons())
	}
	h.press(1, "a:k:cash")
	if !h.tg.last(t).hasButton("a:c:RUB") {
		t.Errorf("currency buttons = %v", h.tg.last(t).buttons())
	}
	h.press(1, "a:c:RUB")
	if !h.tg.last(t).hasButton("a:nd") {
		t.Errorf("default-name button missing: %v", h.tg.last(t).buttons())
	}
	h.press(1, "a:nd")
	if !h.tg.last(t).hasButton("a:b0") {
		t.Errorf("zero-balance button missing: %v", h.tg.last(t).buttons())
	}
	h.press(1, "a:b0")

	h.user(func(u *storage.User) {
		if len(u.Accounts) != 1 {
			t.Fatalf("accounts = %+v", u.Accounts)
		}
		a := u.Accounts[0]
		if a.Kind != storage.KindCash || a.Currency != "RUB" || a.Name != "Наличные "+money.Symbol("RUB") {
			t.Errorf("account = %+v", a)
		}
		if u.DefaultAccountID != a.ID {
			t.Error("first account must become default")
		}
		if len(u.Transactions) != 0 {
			t.Errorf("zero balance must not create a transaction: %+v", u.Transactions)
		}
	})
	if edits := h.tg.byMethod("editMessageText"); !strings.Contains(edits[len(edits)-1].text(), "Счёт добавлен") {
		t.Errorf("last edit = %q", edits[len(edits)-1].text())
	}
	// first account => reply keyboard "ready" message follows
	if got := h.tg.byMethod("sendMessage"); len(got) != 1 || got[0].Body["reply_markup"] == nil {
		t.Errorf("expected the menu message after first account, got %d sends", len(got))
	}
}

func TestAddBankAccountWithTypedNameAndBalance(t *testing.T) {
	h := newHarness(t, "")
	h.press(1, "a:new")
	h.press(1, "a:k:bank")
	h.press(1, "a:c:USD")
	h.type_("  Revolut   Main ")
	contains(t, h.tg.last(t).text(), "Сколько сейчас")
	h.type_("1 500,50")

	h.user(func(u *storage.User) {
		if len(u.Accounts) != 1 {
			t.Fatalf("accounts = %+v", u.Accounts)
		}
		a := u.Accounts[0]
		if a.Name != "Revolut Main" || a.Currency != "USD" || a.Kind != storage.KindBank {
			t.Errorf("account = %+v", a)
		}
		if u.Balance(a.ID) != 150050 {
			t.Errorf("balance = %d", u.Balance(a.ID))
		}
	})
}

func TestAddAccountWithCustomCurrency(t *testing.T) {
	h := newHarness(t, "")
	h.press(1, "a:new")
	h.press(1, "a:k:bank")
	h.press(1, "a:c:other")
	h.type_("не код!")
	contains(t, h.tg.last(t).text(), "Не похоже")
	h.type_("chf")
	h.type_("Swiss")
	h.type_("abc")
	contains(t, h.tg.last(t).text(), "Не понял сумму")
	h.type_("-15000")
	h.user(func(u *storage.User) {
		if len(u.Accounts) != 1 || u.Accounts[0].Currency != "CHF" || u.Balance(u.Accounts[0].ID) != -1500000 {
			t.Errorf("accounts = %+v bal=%v", u.Accounts, u.Balances())
		}
	})
}

func TestAddAccountStaleCallbacksDoNothing(t *testing.T) {
	h := newHarness(t, "")
	h.press(1, "a:b0") // no draft
	h.press(1, "a:nd")
	h.press(1, "a:k:bank")
	h.user(func(u *storage.User) {
		if len(u.Accounts) != 0 {
			t.Errorf("accounts created from stale callbacks: %+v", u.Accounts)
		}
	})
	contains(t, h.tg.last(t).text(), "устарело")
}

func TestQuickExpenseDecreasesBalance(t *testing.T) {
	h := newHarness(t, "")
	acc := h.addAccount("Card", storage.KindBank, "RUB", 100000)
	h.type_("350 кофе")

	draft := h.tg.last(t)
	contains(t, draft.text(), money.Format(35000, "RUB"))
	contains(t, draft.text(), "кофе")
	if !draft.hasButton(h.cat(0)) {
		t.Fatalf("category buttons = %v", draft.buttons())
	}
	if len(h.txs()) != 1 {
		t.Fatal("draft must not be persisted before choosing category")
	}
	h.pressLast(h.cat(0))

	if got := h.balance(acc); got != 100000-35000 {
		t.Errorf("balance = %d, want %d", got, 100000-35000)
	}
	txs := h.txs()
	tx := txs[len(txs)-1]
	if tx.Type != storage.TxExpense || tx.Amount != 35000 || tx.Note != "кофе" || tx.Category != "🛒 Продукты" {
		t.Errorf("tx = %+v", tx)
	}
	last := h.tg.last(t)
	if last.Method != "editMessageText" {
		t.Errorf("result should edit the draft message, got %s", last.Method)
	}
	if !last.hasButton("u:" + strconv.FormatInt(tx.ID, 10)) {
		t.Errorf("undo button missing: %v", last.buttons())
	}
	if h.tg.lastToast(t) != "Записано" {
		t.Errorf("toast = %q", h.tg.lastToast(t))
	}
}

func TestQuickIncome(t *testing.T) {
	h := newHarness(t, "")
	acc := h.addAccount("Card", storage.KindBank, "RUB", 0)
	h.type_("+1000 зарплата")
	contains(t, h.tg.last(t).text(), "Доход")
	h.pressLast(h.cat(0))
	if got := h.balance(acc); got != 100000 {
		t.Errorf("balance = %d, want 100000", got)
	}
	txs := h.txs()
	if len(txs) != 1 || txs[0].Type != storage.TxIncome || txs[0].Category != "💼 Зарплата" {
		t.Errorf("txs = %+v", txs)
	}
}

func TestQuickEntryPicksAccountByCurrency(t *testing.T) {
	h := newHarness(t, "")
	rub := h.addAccount("Rub", storage.KindBank, "RUB", 100000)
	usd := h.addAccount("Usd", storage.KindCash, "USD", 10000)
	h.type_("20$ такси")
	contains(t, h.tg.last(t).text(), money.Format(2000, "USD"))
	h.pressLast(h.cat(2))
	if got := h.balance(usd); got != 8000 {
		t.Errorf("usd balance = %d, want 8000", got)
	}
	if got := h.balance(rub); got != 100000 {
		t.Errorf("rub balance changed to %d", got)
	}
}

func TestQuickEntryUnknownCurrencyAccount(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Rub", storage.KindBank, "RUB", 100)
	h.type_("20 eur обед")
	last := h.tg.last(t)
	contains(t, last.text(), "нет счёта в EUR")
	if !last.hasButton("a:new") {
		t.Errorf("buttons = %v", last.buttons())
	}
	if len(h.txs()) != 1 {
		t.Error("transaction created")
	}
}

func TestQuickEntryWithoutAccountsAsksForAccount(t *testing.T) {
	h := newHarness(t, "")
	h.type_("350 кофе")
	if !h.tg.last(t).hasButton("a:new") {
		t.Errorf("buttons = %v", h.tg.last(t).buttons())
	}
}

func TestGarbageTextGetsHelp(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Card", storage.KindBank, "RUB", 0)
	h.type_("привет")
	contains(t, h.tg.last(t).text(), "Не понял")
	if len(h.txs()) != 0 {
		t.Error("transaction created from garbage")
	}
}

func TestChangeAccountAndNoteBeforeSaving(t *testing.T) {
	h := newHarness(t, "")
	rub := h.addAccount("Rub", storage.KindBank, "RUB", 0)
	cash := h.addAccount("Cash", storage.KindCash, "RUB", 50000)
	h.type_("100") // 100.00 -> 10000 minor units
	id := h.tg.lastSentID()
	h.press(id, "d:a")
	if !h.tg.last(t).hasButton("d:s:" + strconv.FormatInt(cash, 10)) {
		t.Fatalf("buttons = %v", h.tg.last(t).buttons())
	}
	h.press(id, "d:s:"+strconv.FormatInt(cash, 10))
	h.press(id, "d:n")
	h.type_("  мой   комментарий ")
	// note re-sends the draft, so a new message id is current
	if len(h.tg.byMethod("deleteMessage")) != 1 {
		t.Error("old draft message should be deleted")
	}
	newID := h.tg.lastSentID()
	if newID == id {
		t.Fatal("draft was not re-sent")
	}
	cat0 := h.cat(0)
	h.press(id, cat0) // old message is stale now
	if len(h.txs()) != 1 {
		t.Fatal("stale press saved a transaction")
	}
	h.press(newID, cat0)
	txs := h.txs()
	tx := txs[len(txs)-1]
	if tx.AccountID != cash || tx.Note != "мой комментарий" {
		t.Errorf("tx = %+v", tx)
	}
	if h.balance(cash) != 40000 || h.balance(rub) != 0 {
		t.Errorf("balances = %d %d", h.balance(cash), h.balance(rub))
	}
}

func TestCancelDraft(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Card", storage.KindBank, "RUB", 0)
	h.type_("100 x")
	h.pressLast("d:x")
	contains(t, h.tg.last(t).text(), "отменена")
	h.pressLast("d:c:0:x")
	if len(h.txs()) != 0 {
		t.Error("cancelled draft was saved")
	}
}

func TestExpenseViaMenuButton(t *testing.T) {
	h := newHarness(t, "")
	acc := h.addAccount("Card", storage.KindBank, "RUB", 10000)
	h.type_(btnExpense)
	contains(t, h.tg.last(t).text(), "Введите сумму")
	h.type_("12,5 хлеб")
	h.pressLast(h.cat(0))
	if got := h.balance(acc); got != 10000-1250 {
		t.Errorf("balance = %d", got)
	}
}

func TestMenuButtonWithoutAccount(t *testing.T) {
	h := newHarness(t, "")
	h.type_(btnExpense)
	if !h.tg.last(t).hasButton("a:new") {
		t.Errorf("buttons = %v", h.tg.last(t).buttons())
	}
	h.type_(btnTransfer)
	contains(t, h.tg.last(t).text(), "минимум два счёта")
}

func TestUndo(t *testing.T) {
	h := newHarness(t, "")
	acc := h.addAccount("Card", storage.KindBank, "RUB", 100000)
	h.type_("350 кофе")
	h.pressLast(h.cat(0))
	txs := h.txs()
	id := txs[len(txs)-1].ID
	if h.balance(acc) != 65000 {
		t.Fatalf("balance = %d", h.balance(acc))
	}
	h.pressLast("u:" + strconv.FormatInt(id, 10))
	if got := h.balance(acc); got != 100000 {
		t.Errorf("balance after undo = %d", got)
	}
	contains(t, h.tg.last(t).text(), "отменена")
	// second undo is harmless
	h.pressLast("u:" + strconv.FormatInt(id, 10))
	contains(t, h.tg.last(t).text(), "уже удалена")
	if got := h.balance(acc); got != 100000 {
		t.Errorf("balance after double undo = %d", got)
	}
}

func TestUndoUnknownOrGarbageID(t *testing.T) {
	h := newHarness(t, "")
	acc := h.addAccount("Card", storage.KindBank, "RUB", 100)
	h.press(1, "u:99999")
	h.press(1, "u:abc")
	h.press(1, "u")
	if h.balance(acc) != 100 || len(h.txs()) != 1 {
		t.Error("state changed")
	}
}

func TestStaleDraftCallbackAfterNewDraft(t *testing.T) {
	h := newHarness(t, "")
	acc := h.addAccount("Card", storage.KindBank, "RUB", 100000)
	h.type_("100 первый")
	first := h.tg.lastSentID()
	h.type_("200 второй")
	second := h.tg.lastSentID()
	cat0 := h.cat(0)
	if first == second {
		t.Fatal("expected a new message for the second draft")
	}

	h.press(first, cat0)
	if h.balance(acc) != 100000 || len(h.txs()) != 1 {
		t.Fatal("stale callback was applied")
	}
	if got := h.tg.lastToast(t); !strings.Contains(got, "устарело") {
		t.Errorf("toast = %q", got)
	}

	h.press(second, cat0)
	if got := h.balance(acc); got != 100000-20000 {
		t.Errorf("balance = %d, want %d", got, 100000-20000)
	}
	txs := h.txs()
	if txs[len(txs)-1].Note != "второй" {
		t.Errorf("saved wrong draft: %+v", txs[len(txs)-1])
	}
}

func TestDraftCallbackWithoutDraftIsStale(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Card", storage.KindBank, "RUB", 0)
	h.press(7, "d:c:0:x")
	if got := h.tg.lastToast(t); !strings.Contains(got, "устарело") {
		t.Errorf("toast = %q", got)
	}
}

func TestDraftCategoryOutOfRangeDoesNotSave(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Card", storage.KindBank, "RUB", 0)
	h.type_("100 x")
	h.pressLast("d:c:999:zzz")
	if len(h.txs()) != 0 {
		t.Error("saved with invalid category index")
	}
}

func TestDraftSurvivesFailedEditByResending(t *testing.T) {
	h := newHarness(t, "")
	acc := h.addAccount("Card", storage.KindBank, "RUB", 100000)
	h.type_("100 x")
	h.tg.failEdit = true
	h.pressLast(h.cat(0))
	if h.balance(acc) != 90000 {
		t.Errorf("balance = %d", h.balance(acc))
	}
	// fallback to sendMessage with the result
	contains(t, h.tg.last(t).text(), "Расход")
	if h.tg.last(t).Method != "sendMessage" {
		t.Errorf("method = %s", h.tg.last(t).Method)
	}
}

func transferSetup(t *testing.T, ratesURL string) (*harness, int64, int64) {
	h := newHarness(t, ratesURL)
	rub := h.addAccount("Rub", storage.KindBank, "RUB", 1000000)
	usd := h.addAccount("Usd", storage.KindBank, "USD", 0)
	return h, rub, usd
}

func startTransfer(h *harness, from, to int64) {
	h.type_(btnTransfer)
	id := h.tg.lastSentID()
	h.press(id, "tf:f:"+strconv.FormatInt(from, 10))
	h.press(id, "tf:t:"+strconv.FormatInt(to, 10))
}

func TestTransferSameCurrency(t *testing.T) {
	h := newHarness(t, "")
	a := h.addAccount("Card", storage.KindBank, "RUB", 1000000)
	c := h.addAccount("Cash", storage.KindCash, "RUB", 0)
	startTransfer(h, a, c)
	h.type_("5000 снял")
	if h.balance(a) != 500000 || h.balance(c) != 500000 {
		t.Errorf("balances = %d %d", h.balance(a), h.balance(c))
	}
	txs := h.txs()
	tx := txs[len(txs)-1]
	if tx.Type != storage.TxTransfer || tx.Amount != 500000 || tx.ToAmount != 500000 || tx.Note != "снял" {
		t.Errorf("tx = %+v", tx)
	}
}

func TestTransferCrossCurrencyManualSecondAmount(t *testing.T) {
	h, rub, usd := transferSetup(t, "")
	startTransfer(h, rub, usd)
	h.type_("9500")
	last := h.tg.last(t)
	contains(t, last.text(), "Сколько поступило")
	if last.hasButton("tf:r") {
		t.Error("rate button shown although rates are disabled")
	}
	if len(h.txs()) != 1 {
		t.Fatal("transfer saved before second amount")
	}
	h.type_("не число")
	if len(h.txs()) != 1 {
		t.Fatal("transfer saved on invalid second amount")
	}
	h.type_("100")
	if h.balance(rub) != 1000000-950000 || h.balance(usd) != 10000 {
		t.Errorf("balances rub=%d usd=%d", h.balance(rub), h.balance(usd))
	}
	txs := h.txs()
	tx := txs[len(txs)-1]
	if tx.Amount != 950000 || tx.ToAmount != 10000 || tx.AccountID != rub || tx.ToAccountID != usd {
		t.Errorf("tx = %+v", tx)
	}
	contains(t, h.tg.last(t).text(), "Курс")
}

func TestTransferCrossCurrencyRejectsNonPositiveSecondAmount(t *testing.T) {
	h, rub, usd := transferSetup(t, "")
	startTransfer(h, rub, usd)
	h.type_("900")
	h.type_("0")
	h.type_("-5")
	if len(h.txs()) != 1 {
		t.Errorf("transfer saved with non-positive amount: %+v", h.txs())
	}
}

func TestTransferCrossCurrencyUsesRateButton(t *testing.T) {
	h, rub, usd := transferSetup(t, ratesServer(t))
	startTransfer(h, rub, usd)
	h.type_("9000")
	last := h.tg.last(t)
	if !last.hasButton("tf:r") {
		t.Fatalf("rate button missing: %v", last.buttons())
	}
	contains(t, last.text(), money.Format(10000, "USD"))
	h.pressLast("tf:r")
	if h.balance(usd) != 10000 || h.balance(rub) != 1000000-900000 {
		t.Errorf("balances rub=%d usd=%d", h.balance(rub), h.balance(usd))
	}
}

func TestTransferRecordsExchangeLoss(t *testing.T) {
	h, rub, usd := transferSetup(t, ratesServer(t))
	startTransfer(h, rub, usd)
	h.type_("9000")
	h.type_("95")
	txs := h.txs()
	tx := txs[len(txs)-1]
	if tx.MarketToAmount != 10000 || tx.ToAmount != 9500 {
		t.Fatalf("tx = %+v", tx)
	}
	text := h.tg.last(t).text()
	contains(t, text, "Рыночный курс: 1 $ = 90 ₽")
	contains(t, text, "Потеря на обмене: <b>"+money.Format(500, "USD")+"</b> (5\u00a0%)")

	h.type_(btnReport)
	contains(t, h.tg.last(t).text(), "Потери на обмене: <b>"+money.Format(45000, "RUB")+"</b>")
}

func TestTransferWithoutRateHasNoExchangeLoss(t *testing.T) {
	h, rub, usd := transferSetup(t, "")
	startTransfer(h, rub, usd)
	h.type_("9000")
	h.type_("95")
	txs := h.txs()
	if tx := txs[len(txs)-1]; tx.MarketToAmount != 0 {
		t.Fatalf("market amount stored without a rate: %+v", tx)
	}
	if strings.Contains(h.tg.last(t).text(), "на обмене") {
		t.Errorf("loss shown without a rate: %s", h.tg.last(t).text())
	}
}

func TestLossLine(t *testing.T) {
	for _, c := range []struct {
		loss  int64
		share float64
		want  string
	}{
		{500, 0.05, "📉 Потеря на обмене: <b>" + money.Format(500, "USD") + "</b> (5\u00a0%)"},
		{-123, -0.0123, "📈 Выгода на обмене: <b>" + money.Format(123, "USD") + "</b> (1,2\u00a0%)"},
		{0, 0, "✅ Обмен по рыночному курсу"},
	} {
		if got := lossLine(c.loss, "USD", c.share); got != c.want {
			t.Errorf("lossLine(%d) = %q, want %q", c.loss, got, c.want)
		}
	}
}

func TestTransferUndo(t *testing.T) {
	h, rub, usd := transferSetup(t, "")
	startTransfer(h, rub, usd)
	h.type_("900")
	h.type_("10")
	txs := h.txs()
	id := txs[len(txs)-1].ID
	h.pressLast("u:" + strconv.FormatInt(id, 10))
	if h.balance(rub) != 1000000 || h.balance(usd) != 0 {
		t.Errorf("balances rub=%d usd=%d", h.balance(rub), h.balance(usd))
	}
}

func TestTransferCancelAndBack(t *testing.T) {
	h, rub, usd := transferSetup(t, "")
	h.type_(btnTransfer)
	id := h.tg.lastSentID()
	h.press(id, "tf:f:"+strconv.FormatInt(rub, 10))
	contains(t, h.tg.last(t).text(), "Откуда: ")
	h.press(id, "tf:back")
	contains(t, h.tg.last(t).text(), "Откуда?")
	h.press(id, "tf:f:"+strconv.FormatInt(usd, 10))
	h.press(id, "tf:x")
	contains(t, h.tg.last(t).text(), "отменён")
	h.type_("100") // now treated as quick expense, not a transfer
	if h.balance(rub) != 1000000 {
		t.Error("balance changed")
	}
}

func TestTransferToSameAccountIsRejected(t *testing.T) {
	h, rub, _ := transferSetup(t, "")
	h.type_(btnTransfer)
	id := h.tg.lastSentID()
	h.press(id, "tf:f:"+strconv.FormatInt(rub, 10))
	h.press(id, "tf:t:"+strconv.FormatInt(rub, 10))
	h.type_("100")
	for _, tx := range h.txs() {
		if tx.Type == storage.TxTransfer {
			t.Errorf("transfer to the same account was saved: %+v", tx)
		}
	}
}

func TestTransferStaleCallback(t *testing.T) {
	h, rub, usd := transferSetup(t, "")
	h.type_(btnTransfer)
	old := h.tg.lastSentID()
	h.type_(btnTransfer)
	h.press(old, "tf:f:"+strconv.FormatInt(rub, 10))
	if got := h.tg.lastToast(t); !strings.Contains(got, "устарело") {
		t.Errorf("toast = %q", got)
	}
	_ = usd
}

func seedHistory(h *harness, acc int64, n int) {
	h.t.Helper()
	err := h.b.store.Update(testUser, func(u *storage.User) error {
		for i := 1; i <= n; i++ {
			u.AddTransaction(storage.Transaction{Type: storage.TxExpense, AccountID: acc, Amount: int64(i) * 100, Note: "n" + strconv.Itoa(i)}, time.Now())
		}
		return nil
	})
	if err != nil {
		h.t.Fatal(err)
	}
}

func TestHistoryPagination(t *testing.T) {
	h := newHarness(t, "")
	acc := h.addAccount("Card", storage.KindBank, "RUB", 0)
	seedHistory(h, acc, 25)

	h.type_(btnHistory)
	id := h.tg.lastSentID()
	p1 := h.tg.last(t)
	// newest first
	contains(t, p1.text(), "1. ")
	contains(t, p1.text(), "n25")
	contains(t, p1.text(), "10. ")
	contains(t, p1.text(), "n16")
	if strings.Contains(p1.text(), "11. ") || strings.Contains(p1.text(), "n15") {
		t.Errorf("first page leaks later items: %s", p1.text())
	}
	if !p1.hasButton("h:10:0") {
		t.Errorf("next button missing: %v", p1.buttons())
	}
	for _, d := range p1.buttons() {
		if strings.HasPrefix(d, "h:") && d != "h:10:0" {
			t.Errorf("first page must not have prev button, got %s", d)
		}
	}

	h.press(id, "h:10:0")
	p2 := h.tg.last(t)
	contains(t, p2.text(), "11. ")
	contains(t, p2.text(), "n15")
	contains(t, p2.text(), "20. ")
	if !p2.hasButton("h:20:0") || !p2.hasButton("h:0:0") {
		t.Errorf("page 2 buttons = %v", p2.buttons())
	}

	h.press(id, "h:20:0")
	p3 := h.tg.last(t)
	contains(t, p3.text(), "21. ")
	contains(t, p3.text(), "n1")
	if strings.Contains(p3.text(), "26. ") {
		t.Error("page 3 has too many items")
	}
	if p3.hasButton("h:30:0") {
		t.Error("last page must not have next button")
	}
	if !p3.hasButton("h:10:0") {
		t.Errorf("page 3 buttons = %v", p3.buttons())
	}

	// out of range offset snaps to the last page
	h.press(id, "h:999:0")
	contains(t, h.tg.last(t).text(), "21. ")
}

func TestHistoryDayTotals(t *testing.T) {
	h := newHarness(t, "")
	rub := h.addAccount("Card", storage.KindBank, "RUB", 0)
	usd := h.addAccount("Cash", storage.KindCash, "USD", 0)
	at := func(day int) time.Time { return time.Date(2024, time.March, day, 12, 0, 0, 0, time.UTC) }
	transfer := storage.Transaction{Type: storage.TxTransfer, AccountID: rub, Amount: 9000, ToAccountID: usd, ToAmount: 100}
	err := h.b.store.Update(testUser, func(u *storage.User) error {
		u.AddTransaction(transfer, at(14))
		u.AddTransaction(storage.Transaction{Type: storage.TxExpense, AccountID: rub, Amount: 100000}, at(15))
		u.AddTransaction(storage.Transaction{Type: storage.TxExpense, AccountID: rub, Amount: 50000}, at(15))
		u.AddTransaction(storage.Transaction{Type: storage.TxExpense, AccountID: usd, Amount: 2000}, at(15))
		u.AddTransaction(storage.Transaction{Type: storage.TxIncome, AccountID: rub, Amount: 300000}, at(15))
		u.AddTransaction(transfer, at(15))
		for range 12 {
			u.AddTransaction(storage.Transaction{Type: storage.TxExpense, AccountID: rub, Amount: 100}, at(16))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// the day spans two pages, each shows the total of the whole day
	day16 := "<b>16 марта 2024</b>\n<i>Итого: ➖ " + money.Format(1200, "RUB") + "</i>\n"
	h.type_(btnHistory)
	id := h.tg.lastSentID()
	contains(t, h.tg.last(t).text(), day16)

	h.press(id, "h:10:0")
	p2 := h.tg.last(t).text()
	contains(t, p2, day16)
	contains(t, p2, "<b>15 марта 2024</b>\n<i>Итого: ➖ "+money.Format(150000, "RUB")+", "+money.Format(2000, "USD")+" · ➕ "+money.Format(300000, "RUB")+"</i>\n")
	if strings.Contains(p2, "14 марта 2024</b>\n<i>Итого") {
		t.Errorf("transfers must not make a total: %s", p2)
	}

	// the account view totals only that account
	h.press(id, "h:0:"+strconv.FormatInt(usd, 10))
	contains(t, h.tg.last(t).text(), "<b>15 марта 2024</b>\n<i>Итого: ➖ "+money.Format(2000, "USD")+"</i>\n")
}

func TestHistoryDayNetInBaseCurrency(t *testing.T) {
	setup := func(t *testing.T, ratesURL string) *harness {
		h := newHarness(t, ratesURL)
		rub := h.addAccount("Card", storage.KindBank, "RUB", 0)
		usd := h.addAccount("Cash", storage.KindCash, "USD", 0)
		at := func(day int) time.Time { return time.Date(2024, time.March, day, 12, 0, 0, 0, time.UTC) }
		err := h.b.store.Update(testUser, func(u *storage.User) error {
			// mixed currencies
			u.AddTransaction(storage.Transaction{Type: storage.TxExpense, AccountID: rub, Amount: 100000}, at(14))
			u.AddTransaction(storage.Transaction{Type: storage.TxExpense, AccountID: usd, Amount: 1000}, at(14)) // 10 USD = 900 RUB
			u.AddTransaction(storage.Transaction{Type: storage.TxIncome, AccountID: rub, Amount: 300000}, at(14))
			// base currency, expense and income
			u.AddTransaction(storage.Transaction{Type: storage.TxExpense, AccountID: rub, Amount: 40000}, at(15))
			u.AddTransaction(storage.Transaction{Type: storage.TxIncome, AccountID: rub, Amount: 10000}, at(15))
			// a single amount in the base currency
			u.AddTransaction(storage.Transaction{Type: storage.TxExpense, AccountID: rub, Amount: 5000}, at(16))
			// foreign currency only
			u.AddTransaction(storage.Transaction{Type: storage.TxExpense, AccountID: usd, Amount: 2000}, at(17))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	const label = "<i>Итог в основной валюте: "
	const footer = "по текущему курсу"

	t.Run("with rates", func(t *testing.T) {
		h := setup(t, ratesServer(t))
		h.type_(btnHistory)
		text := h.tg.last(t).text()
		perCurrency := "<i>Итого: ➖ " + money.Format(100000, "RUB") + ", " + money.Format(1000, "USD") + " · ➕ " + money.Format(300000, "RUB") + "</i>\n"
		contains(t, text, "<b>14 марта 2024</b>\n"+perCurrency+label+"≈ "+money.FormatSigned(110000, "RUB")+"</i>\n")
		contains(t, text, "<b>15 марта 2024</b>\n<i>Итого: ➖ "+money.Format(40000, "RUB")+" · ➕ "+money.Format(10000, "RUB")+"</i>\n"+label+money.FormatSigned(-30000, "RUB")+"</i>\n")
		contains(t, text, "<b>16 марта 2024</b>\n<i>Итого: ➖ "+money.Format(5000, "RUB")+"</i>\n2. ")
		contains(t, text, "<b>17 марта 2024</b>\n<i>Итого: ➖ "+money.Format(2000, "USD")+"</i>\n"+label+"≈ "+money.FormatSigned(-180000, "RUB")+"</i>\n")
		contains(t, text, footer)
	})

	t.Run("without rates", func(t *testing.T) {
		h := setup(t, "")
		h.type_(btnHistory)
		text := h.tg.last(t).text()
		// the rouble part is still totalled, the dollars are named as left out
		contains(t, text, label+money.FormatSigned(200000, "RUB")+" (без учёта: "+money.Format(1000, "USD")+")</i>\n")
		// nothing to convert: only the per-currency line remains
		contains(t, text, "<b>17 марта 2024</b>\n<i>Итого: ➖ "+money.Format(2000, "USD")+"</i>\n1. ")
		if strings.Contains(text, footer) {
			t.Errorf("nothing was converted, footer must be absent: %s", text)
		}
	})
}

func TestHistoryEmpty(t *testing.T) {
	h := newHarness(t, "")
	h.type_(btnHistory)
	contains(t, h.tg.last(t).text(), "Операций пока нет")
}

func TestHistoryOpenAndDeleteTransaction(t *testing.T) {
	h := newHarness(t, "")
	acc := h.addAccount("Card", storage.KindBank, "RUB", 100000)
	seedHistory(h, acc, 3)
	before := h.balance(acc)
	txs := h.txs()
	target := txs[len(txs)-1] // newest, 300
	h.type_(btnHistory)
	id := h.tg.lastSentID()
	tid := strconv.FormatInt(target.ID, 10)
	if !h.tg.last(t).hasButton("tx:" + tid + ":0:0") {
		t.Fatalf("buttons = %v", h.tg.last(t).buttons())
	}
	h.press(id, "tx:"+tid+":0:0")
	if !h.tg.last(t).hasButton("txd:" + tid + ":0:0") {
		t.Fatalf("delete button missing: %v", h.tg.last(t).buttons())
	}
	h.press(id, "txd:"+tid+":0:0")
	if got := h.balance(acc); got != before+target.Amount {
		t.Errorf("balance = %d, want %d", got, before+target.Amount)
	}
	if len(h.txs()) != 3 { // adjust + 2 seeded
		t.Errorf("txs = %d", len(h.txs()))
	}
	h.press(id, "txd:"+tid+":0:0")
	contains(t, h.tg.last(t).text(), "уже удалена")
}

func TestAccountDeletionWithTransactionsArchives(t *testing.T) {
	h := newHarness(t, "")
	a := h.addAccount("A", storage.KindBank, "RUB", 100000)
	b := h.addAccount("B", storage.KindBank, "RUB", 0)
	sa := strconv.FormatInt(a, 10)

	h.press(1, "a:del:"+sa)
	contains(t, h.tg.last(t).text(), "операции по нему останутся")
	h.press(1, "a:dy:"+sa)

	h.user(func(u *storage.User) {
		acc := u.Account(a)
		if acc == nil || !acc.Archived {
			t.Errorf("account A should be archived, got %+v", acc)
		}
		if u.DefaultAccountID != b {
			t.Errorf("default = %d, want %d", u.DefaultAccountID, b)
		}
		if len(u.Transactions) != 1 {
			t.Errorf("transactions lost: %d", len(u.Transactions))
		}
	})
	last := h.tg.last(t)
	if last.hasButton("a:v:" + sa) {
		t.Error("archived account still listed")
	}
	if !last.hasButton("a:v:" + strconv.FormatInt(b, 10)) {
		t.Error("remaining account missing from list")
	}
	// archived account no longer affects quick entry
	h.type_("10 x")
	h.pressLast(h.cat(0))
	if h.balance(b) != -1000 {
		t.Errorf("expense went to wrong account: a=%d b=%d", h.balance(a), h.balance(b))
	}
	// history still readable with the archived account
	h.type_(btnHistory)
	contains(t, h.tg.last(t).text(), "A")
	// deleting it again reports gone
	h.press(1, "a:dy:"+sa)
	contains(t, h.tg.last(t).text(), "не найден")
}

func TestAccountDeletionWithoutTransactionsRemoves(t *testing.T) {
	h := newHarness(t, "")
	a := h.addAccount("A", storage.KindBank, "RUB", 0)
	h.press(1, "a:dy:"+strconv.FormatInt(a, 10))
	h.user(func(u *storage.User) {
		if len(u.Accounts) != 0 || u.DefaultAccountID != 0 {
			t.Errorf("account not removed: %+v default=%d", u.Accounts, u.DefaultAccountID)
		}
	})
}

func TestMakeDefaultAccount(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("A", storage.KindBank, "RUB", 0)
	b := h.addAccount("B", storage.KindBank, "RUB", 0)
	h.press(1, "a:def:"+strconv.FormatInt(b, 10))
	h.user(func(u *storage.User) {
		if u.DefaultAccountID != b {
			t.Errorf("default = %d", u.DefaultAccountID)
		}
	})
	h.press(1, "a:def:9999")
	h.user(func(u *storage.User) {
		if u.DefaultAccountID != b {
			t.Errorf("default changed to unknown account: %d", u.DefaultAccountID)
		}
	})
}

func TestRenameAndAdjustAccount(t *testing.T) {
	h := newHarness(t, "")
	a := h.addAccount("Old", storage.KindBank, "RUB", 100000)
	sa := strconv.FormatInt(a, 10)
	h.press(1, "a:rn:"+sa)
	h.type_("New name")
	h.user(func(u *storage.User) {
		if u.Account(a).Name != "New name" {
			t.Errorf("name = %q", u.Account(a).Name)
		}
	})
	h.press(1, "a:adj:"+sa)
	h.type_("1200")
	if got := h.balance(a); got != 120000 {
		t.Errorf("balance = %d, want 120000", got)
	}
	txs := h.txs()
	if last := txs[len(txs)-1]; last.Type != storage.TxAdjust || last.Amount != 20000 {
		t.Errorf("adjust tx = %+v", last)
	}
	// same balance => no new transaction
	n := len(h.txs())
	h.press(1, "a:adj:"+sa)
	h.type_("1200")
	if len(h.txs()) != n {
		t.Error("no-op adjust created a transaction")
	}
}

func TestReportShowsTotals(t *testing.T) {
	h := newHarness(t, "")
	acc := h.addAccount("Card", storage.KindBank, "RUB", 0)
	err := h.b.store.Update(testUser, func(u *storage.User) error {
		now := time.Now()
		u.AddTransaction(storage.Transaction{Type: storage.TxIncome, AccountID: acc, Amount: 100000, Category: "💼 Зарплата"}, now)
		u.AddTransaction(storage.Transaction{Type: storage.TxExpense, AccountID: acc, Amount: 35000, Category: "🍽 Кафе"}, now)
		u.AddTransaction(storage.Transaction{Type: storage.TxExpense, AccountID: acc, Amount: 15000, Category: "🛒 Продукты"}, now)
		// previous month: must be excluded
		u.AddTransaction(storage.Transaction{Type: storage.TxExpense, AccountID: acc, Amount: 999900, Category: "📦 Другое"}, now.AddDate(0, -1, 0))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	h.type_(btnReport)
	txt := h.tg.last(t).text()
	contains(t, txt, "Доходы: <b>"+money.Format(100000, "RUB"))
	contains(t, txt, "Расходы: <b>"+money.Format(50000, "RUB"))
	contains(t, txt, "Итог: <b>"+money.FormatSigned(50000, "RUB"))
	contains(t, txt, "Кафе")
	contains(t, txt, "70%")
	if strings.Contains(txt, "Другое") {
		t.Error("previous month leaked into the report")
	}
	if !h.tg.last(t).hasButton("r:" + time.Date(time.Now().Year(), time.Now().Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -1, 0).Format("2006-01")) {
		t.Errorf("prev month button missing: %v", h.tg.last(t).buttons())
	}
}

func TestReportConvertsCurrencies(t *testing.T) {
	h := newHarness(t, ratesServer(t))
	rub := h.addAccount("Rub", storage.KindBank, "RUB", 0)
	usd := h.addAccount("Usd", storage.KindBank, "USD", 0)
	_ = h.b.store.Update(testUser, func(u *storage.User) error {
		now := time.Now()
		u.AddTransaction(storage.Transaction{Type: storage.TxExpense, AccountID: rub, Amount: 100000}, now)
		u.AddTransaction(storage.Transaction{Type: storage.TxExpense, AccountID: usd, Amount: 1000}, now) // 10 USD = 900 RUB
		return nil
	})
	h.type_(btnReport)
	contains(t, h.tg.last(t).text(), "Расходы: <b>"+money.Format(100000+90000, "RUB"))
}

func TestReportEmptyMonthAndBadMonthCallback(t *testing.T) {
	h := newHarness(t, "")
	h.type_(btnReport)
	contains(t, h.tg.last(t).text(), "операций нет")
	h.press(1, "r:2020-01")
	contains(t, h.tg.last(t).text(), "Январь 2020")
	h.press(1, "r:garbage")
	contains(t, h.tg.last(t).text(), strconv.Itoa(time.Now().Year()))
}

func TestBalanceWithRatesShowsTotal(t *testing.T) {
	h := newHarness(t, ratesServer(t))
	h.addAccount("Rub", storage.KindBank, "RUB", 900000)
	h.addAccount("Usd", storage.KindBank, "USD", 10000) // 100 USD = 9000 RUB
	h.type_(btnBalance)
	contains(t, h.tg.last(t).text(), "Всего ≈ <b>"+money.Format(1800000, "RUB"))
}

func TestBalanceRatesUnavailable(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Rub", storage.KindBank, "RUB", 900000)
	h.addAccount("Usd", storage.KindBank, "USD", 10000)
	h.type_(btnBalance)
	txt := h.tg.last(t).text()
	// RUB is the base currency and converts 1:1; USD has no rate and is listed separately.
	contains(t, txt, "без учёта (нет курса): "+money.Format(10000, "USD"))
}

func TestCancelCommandResetsPendingInput(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Card", storage.KindBank, "RUB", 0)
	h.type_(btnExpense)
	h.type_("/cancel")
	h.type_("не сумма")
	contains(t, h.tg.last(t).text(), "Не понял")
}

func TestCommandWithBotSuffix(t *testing.T) {
	h := newHarness(t, "")
	h.type_("/start@financer_bot")
	if len(h.tg.byMethod("sendMessage")) == 0 {
		t.Error("no response to /start@bot")
	}
}

func TestHTMLEscapingOfUserText(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Card", storage.KindBank, "RUB", 0)
	h.type_("100 <b>x</b> & y")
	txt := h.tg.last(t).text()
	if strings.Contains(txt, "<b>x</b>") {
		t.Errorf("user HTML not escaped: %s", txt)
	}
	contains(t, txt, "&lt;b&gt;x&lt;/b&gt; &amp; y")
}

func TestSettingsCategoriesAddAndDelete(t *testing.T) {
	h := newHarness(t, "")
	h.press(1, "s:ca:e")
	h.type_("🐶 Питомец")
	h.user(func(u *storage.User) {
		cats := u.Categories(storage.TxExpense)
		if cats[len(cats)-1] != "🐶 Питомец" {
			t.Errorf("cats = %v", cats)
		}
	})
	h.press(1, "s:ca:e")
	h.type_("🐶 питомец") // duplicate, case-insensitive
	contains(t, h.tg.last(t).text(), "уже есть")
	var n int
	h.user(func(u *storage.User) { n = len(u.ExpenseCategories) })
	h.press(1, "s:c:e")
	del0 := h.btnWithPrefix("s:cd:e:0:")
	h.press(1, "s:cd:e:0:wronghash") // stale hash must not delete
	h.user(func(u *storage.User) {
		if len(u.ExpenseCategories) != n {
			t.Errorf("category deleted with wrong hash")
		}
	})
	h.press(1, del0)
	h.user(func(u *storage.User) {
		if len(u.ExpenseCategories) != n-1 {
			t.Errorf("category not deleted")
		}
	})
	h.press(1, "s:cd:e:999:zzz")
	h.user(func(u *storage.User) {
		if len(u.ExpenseCategories) != n-1 {
			t.Errorf("out-of-range delete changed categories")
		}
	})
}

func TestSettingsBaseCurrency(t *testing.T) {
	h := newHarness(t, "")
	h.press(1, "s:bc:EUR")
	h.user(func(u *storage.User) {
		if u.BaseCurrency != "EUR" {
			t.Errorf("base = %q", u.BaseCurrency)
		}
	})
	h.press(1, "s:bc:bad!")
	h.user(func(u *storage.User) {
		if u.BaseCurrency != "EUR" {
			t.Errorf("invalid code accepted: %q", u.BaseCurrency)
		}
	})
}

func TestExportCSV(t *testing.T) {
	h := newHarness(t, "")
	h.press(1, "s:x")
	contains(t, h.tg.last(t).text(), "нечего выгружать")
	acc := h.addAccount("Card", storage.KindBank, "RUB", 100)
	_ = acc
	h.press(1, "s:x")
	// sendDocument is multipart and not JSON; it is recorded with an empty body.
	if len(h.tg.byMethod("sendDocument")) != 1 {
		t.Errorf("sendDocument calls = %d", len(h.tg.byMethod("sendDocument")))
	}
}

func TestSafeCell(t *testing.T) {
	for in, want := range map[string]string{"": "", "abc": "abc", "=SUM(A1)": "'=SUM(A1)", "+1": "'+1", "-1": "'-1", "@x": "'@x"} {
		if got := safeCell(in); got != want {
			t.Errorf("safeCell(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCallbackAlwaysAnswered(t *testing.T) {
	h := newHarness(t, "")
	h.pressAs(555, 1, "x")
	h.press(1, "zzz:unknown")
	h.press(1, "d")
	if got := len(h.tg.byMethod("answerCallbackQuery")); got != 3 {
		t.Errorf("answerCallbackQuery calls = %d, want 3", got)
	}
}

// catCB builds a category callback with the name fingerprint, the same way the bot does.
func (h *harness) catCB(prefix string, typ storage.TxType, idx int) string {
	cb := prefix + ":" + strconv.Itoa(idx)
	h.user(func(u *storage.User) {
		if cats := u.Categories(typ); idx < len(cats) {
			cb += ":" + catHash(cats[idx])
		}
	})
	return cb
}

func TestDraftCategoryWithWrongHashIsStale(t *testing.T) {
	h := newHarness(t, "")
	acc := h.addAccount("Card", storage.KindBank, "RUB", 100000)
	h.type_("100 x")
	h.pressLast("d:c:0:wronghash")
	if h.balance(acc) != 100000 || len(h.txs()) != 1 {
		t.Error("callback with wrong hash was applied")
	}
	h.pressLast("d:c:0") // legacy format without hash
	if len(h.txs()) != 1 {
		t.Error("callback without hash was applied")
	}
	// the draft is still usable afterwards? it is stale by contract; just ensure no panic
}

func TestUnknownCommandWhileAwaitingInputIsNotConsumed(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Card", storage.KindBank, "RUB", 0)
	h.type_(btnExpense)
	h.type_("/foo")
	contains(t, h.tg.last(t).text(), "Неизвестная команда")
	if len(h.txs()) != 0 {
		t.Error("transaction created from command")
	}
	h.type_("50") // still awaiting amount
	contains(t, h.tg.last(t).text(), "Выберите категорию")
}

func TestAddCreditCard(t *testing.T) {
	h := newHarness(t, "")
	h.press(1, "a:new")
	h.press(1, "a:k:credit")
	h.press(1, "a:c:RUB")
	h.type_("Платинум")
	contains(t, h.tg.last(t).text(), "долг")
	h.type_("-5")
	contains(t, h.tg.last(t).text(), "положительным")
	h.type_("15 000")
	contains(t, h.tg.last(t).text(), "доступно")
	h.type_("85000")
	contains(t, h.tg.last(t).text(), "минимальный платёж по выписке")
	h.type_("3000")
	contains(t, h.tg.last(t).text(), "До какого числа")
	h.type_("31.02.2099")
	contains(t, h.tg.last(t).text(), "Не понял дату")
	h.type_("01.01.2000") // too far in the past
	contains(t, h.tg.last(t).text(), "Не понял дату")
	h.type_("15.11.2099")
	contains(t, h.tg.last(t).text(), "погасить весь долг")
	h.type_("25.11.2099")

	h.user(func(u *storage.User) {
		if len(u.Accounts) != 1 {
			t.Fatalf("accounts = %+v", u.Accounts)
		}
		a := u.Accounts[0]
		if a.Kind != storage.KindCredit || a.CreditLimit != 10000000 || a.MinPayment != 300000 || a.StatementAt.IsZero() ||
			a.MinPaymentDue.Format("2006-01-02") != "2099-11-15" || a.RepayBy.Format("2006-01-02") != "2099-11-25" {
			t.Errorf("account = %+v", a)
		}
		if a.PaymentAmount != 0 || a.PaymentDay != 0 {
			t.Errorf("monthly payment must not be set on a credit card: %+v", a)
		}
		if u.Balance(a.ID) != -1500000 {
			t.Errorf("balance = %d", u.Balance(a.ID))
		}
	})
	h.press(1, "bal")
	got := h.tg.last(t).text()
	contains(t, got, "Кредитные карты")
	contains(t, got, "долг <b>"+money.Format(1500000, "RUB"))
	contains(t, got, "доступно "+money.Format(8500000, "RUB"))
	contains(t, got, "15 ноября 2099 — Платинум · мин. платёж <b>"+money.Format(300000, "RUB"))
	contains(t, got, "25 ноября 2099 — Платинум · весь долг <b>"+money.Format(1500000, "RUB"))
}
func TestAddLoanSkippingPayment(t *testing.T) {
	h := newHarness(t, "")
	h.press(1, "a:new")
	h.press(1, "a:k:loan")
	h.press(1, "a:c:RUB")
	h.type_("Ипотека")
	h.type_("2000000")
	// loans have no "available" step
	if !h.tg.last(t).hasButton("a:ps") {
		t.Fatalf("expected payment amount step, buttons = %v", h.tg.last(t).buttons())
	}
	h.press(1, "a:ps")
	h.press(1, "a:pds")
	h.user(func(u *storage.User) {
		if len(u.Accounts) != 1 {
			t.Fatalf("accounts = %+v", u.Accounts)
		}
		a := u.Accounts[0]
		if a.Kind != storage.KindLoan || a.CreditLimit != 0 || a.PaymentAmount != 0 || a.PaymentDay != 0 || u.Balance(a.ID) != -200000000 {
			t.Errorf("account = %+v, balance %d", a, u.Balance(a.ID))
		}
	})
	h.press(1, "bal")
	contains(t, h.tg.last(t).text(), "Кредиты")
	if strings.Contains(h.tg.last(t).text(), "Ближайшие платежи") {
		t.Error("no payment day => no upcoming payments")
	}
}

func TestCreditStaleSkipCallbacks(t *testing.T) {
	h := newHarness(t, "")
	for _, cb := range []string{"a:d0", "a:ls", "a:ps", "a:pds"} {
		h.press(1, cb)
		contains(t, h.tg.last(t).text(), "устарело")
	}
	// a skip button from another step must not apply
	h.press(1, "a:new")
	h.press(1, "a:k:credit")
	h.press(1, "a:c:RUB")
	h.type_("Карта")
	h.press(1, "a:pds")
	contains(t, h.tg.last(t).text(), "устарело")
	h.user(func(u *storage.User) {
		if len(u.Accounts) != 0 {
			t.Errorf("accounts = %+v", u.Accounts)
		}
	})
}

func TestEditCreditPaymentLimitAndDebt(t *testing.T) {
	h := newHarness(t, "")
	a := h.addAccount("Кредитка", storage.KindCredit, "RUB", -1000000)
	sa := strconv.FormatInt(a, 10)

	h.press(1, "a:v:"+sa)
	if last := h.tg.last(t); !last.hasButton("a:mp:"+sa) || !last.hasButton("a:rb:"+sa) || !last.hasButton("a:lim:"+sa) || last.hasButton("a:pay:"+sa) {
		t.Errorf("buttons = %v", last.buttons())
	}
	contains(t, h.tg.last(t).text(), "Долг: <b>"+money.Format(1000000, "RUB"))

	h.press(1, "a:lim:"+sa)
	h.type_("40000") // available 40 000 with debt 10 000 => limit 50 000
	h.user(func(u *storage.User) {
		if l := u.Account(a).CreditLimit; l != 5000000 {
			t.Errorf("limit = %d", l)
		}
	})

	h.press(1, "a:adj:"+sa)
	contains(t, h.tg.last(t).text(), "долг")
	h.type_("12000")
	if got := h.balance(a); got != -1200000 {
		t.Errorf("balance = %d, want -1200000", got)
	}
	contains(t, h.tg.last(t).text(), "Доступно: <b>"+money.Format(3800000, "RUB"))

	// the monthly payment belongs to loans only
	h.press(1, "a:pay:"+sa)
	if h.sessionStep() != stepIdle {
		t.Error("monthly payment edit started on a credit card")
	}
}

func TestEditLoanPayment(t *testing.T) {
	h := newHarness(t, "")
	a := h.addAccount("Кредит", storage.KindLoan, "RUB", -1000000)
	sa := strconv.FormatInt(a, 10)
	h.press(1, "a:v:"+sa)
	if last := h.tg.last(t); !last.hasButton("a:pay:"+sa) || last.hasButton("a:mp:"+sa) || last.hasButton("a:lim:"+sa) {
		t.Errorf("buttons = %v", last.buttons())
	}
	h.press(1, "a:pay:"+sa)
	h.type_("2500")
	h.type_("10")
	h.user(func(u *storage.User) {
		if acc := u.Account(a); acc.PaymentAmount != 250000 || acc.PaymentDay != 10 {
			t.Errorf("payment = %d / %d", acc.PaymentAmount, acc.PaymentDay)
		}
	})
	contains(t, h.tg.last(t).text(), "Платёж сохранён")
	contains(t, h.tg.last(t).text(), "10-го числа")
	h.press(1, "a:pc:"+sa)
	h.user(func(u *storage.User) {
		if acc := u.Account(a); acc.PaymentAmount != 0 || acc.PaymentDay != 0 {
			t.Errorf("payment not cleared: %+v", acc)
		}
	})
}

func TestCreditStatementMinPaymentProgress(t *testing.T) {
	h := newHarness(t, "")
	card := h.addAccount("Дебетовая", storage.KindBank, "RUB", 5000000)
	credit := h.addAccount("Кредитка", storage.KindCredit, "RUB", -2000000)
	sc := strconv.FormatInt(credit, 10)

	h.press(1, "a:mp:"+sc)
	h.type_("3000")
	h.type_("15.11.2099")
	contains(t, h.tg.last(t).text(), "Минимальный платёж сохранён")
	contains(t, h.tg.last(t).text(), "Мин. платёж: <b>"+money.Format(300000, "RUB")+"</b> до 15 ноября 2099")

	startTransfer(h, card, credit)
	h.type_("1000")
	h.press(1, "a:v:"+sc)
	contains(t, h.tg.last(t).text(), "осталось "+money.Format(200000, "RUB"))
	h.press(1, "bal")
	contains(t, h.tg.last(t).text(), "мин. платёж <b>"+money.Format(200000, "RUB"))

	startTransfer(h, card, credit)
	h.type_("2500")
	h.press(1, "a:v:"+sc)
	contains(t, h.tg.last(t).text(), "✅ внесён")
	h.press(1, "bal")
	if strings.Contains(h.tg.last(t).text(), "мин. платёж") {
		t.Error("a paid minimum payment must leave the upcoming list")
	}

	h.press(1, "a:rb:"+sc)
	h.type_("25.11.2099")
	contains(t, h.tg.last(t).text(), "Погасить весь долг до 25 ноября 2099")

	h.press(1, "a:mpc:"+sc)
	h.press(1, "a:rbc:"+sc)
	h.user(func(u *storage.User) {
		a := u.Account(credit)
		if a.MinPayment != 0 || !a.MinPaymentDue.IsZero() || !a.StatementAt.IsZero() || !a.RepayBy.IsZero() {
			t.Errorf("statement not cleared: %+v", a)
		}
	})
}

func TestCreditStatementOverdue(t *testing.T) {
	h := newHarness(t, "")
	credit := h.addAccount("Кредитка", storage.KindCredit, "RUB", -2000000)
	past := civilDate(time.Now()).AddDate(0, 0, -3)
	_ = h.b.store.Update(testUser, func(u *storage.User) error {
		a := u.Account(credit)
		a.MinPayment, a.MinPaymentDue, a.StatementAt, a.RepayBy = 300000, past, time.Now(), past
		return nil
	})
	h.press(1, "a:v:"+strconv.FormatInt(credit, 10))
	contains(t, h.tg.last(t).text(), "⚠️ просрочен")
	contains(t, h.tg.last(t).text(), "Льготный период закончился")
	h.press(1, "bal")
	contains(t, h.tg.last(t).text(), "⚠️ ")
}

func TestCreditWithoutDebtSkipsStatement(t *testing.T) {
	h := newHarness(t, "")
	h.press(1, "a:new")
	h.press(1, "a:k:credit")
	h.press(1, "a:c:RUB")
	h.type_("Новая")
	h.press(1, "a:d0")
	h.type_("100000")
	h.user(func(u *storage.User) {
		if len(u.Accounts) != 1 || u.Accounts[0].CreditLimit != 10000000 {
			t.Fatalf("accounts = %+v", u.Accounts)
		}
	})
}

func TestParseDate(t *testing.T) {
	today := time.Date(2026, 10, 30, 0, 0, 0, 0, time.UTC)
	d := func(y int, m time.Month, day int) time.Time { return time.Date(y, m, day, 0, 0, 0, 0, time.UTC) }
	ok := map[string]time.Time{
		"30":         d(2026, 10, 30),
		"5":          d(2026, 11, 5),
		"31":         d(2026, 10, 31),
		"15.11":      d(2026, 11, 15),
		"15.01":      d(2027, 1, 15), // next year
		"29.02":      d(2028, 2, 29), // 2027 has no Feb 29
		"15.11.2026": d(2026, 11, 15),
		"15.11.27":   d(2027, 11, 15),
		"15/11":      d(2026, 11, 15),
		"2026-11-25": d(2026, 11, 25),
		"29.10.2026": d(2026, 10, 29), // an overdue statement
		"1.1.2026":   d(2026, 1, 1),
	}
	for in, want := range ok {
		if got, ok := parseDate(in, today); !ok || !got.Equal(want) {
			t.Errorf("parseDate(%q) = %v %v, want %v", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "0", "32", "abc", "31.11", "1.13", "1.1.2020", "1.1.2200", "2026-13-01", "1.2.3.4"} {
		if _, ok := parseDate(in, today); ok {
			t.Errorf("parseDate(%q) must fail", in)
		}
	}
}
func TestPayingOffCreditCardByTransfer(t *testing.T) {
	h := newHarness(t, "")
	card := h.addAccount("Дебетовая", storage.KindBank, "RUB", 5000000)
	credit := h.addAccount("Кредитка", storage.KindCredit, "RUB", -1000000)
	startTransfer(h, card, credit)
	h.type_("4000")
	if got := h.balance(credit); got != -600000 {
		t.Errorf("credit balance = %d", got)
	}
}

func TestPaymentDayIgnoredForBankAccount(t *testing.T) {
	h := newHarness(t, "")
	a := h.addAccount("Карта", storage.KindBank, "RUB", 0)
	h.press(1, "a:pay:"+strconv.FormatInt(a, 10))
	h.user(func(u *storage.User) {
		if u.Account(a).PaymentDay != 0 {
			t.Error("payment set on a bank account")
		}
	})
	if h.sessionStep() != stepIdle {
		t.Error("session must stay idle")
	}
}

func (h *harness) sessionStep() step { return h.b.sess(testUser).step }

func TestParsePayDay(t *testing.T) {
	for in, want := range map[string]int{"1": 1, " 31 ": 31, "15.11": 15, "05.12.2026": 5, "7/1": 7} {
		if got, ok := parsePayDay(in); !ok || got != want {
			t.Errorf("parsePayDay(%q) = %d %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "0", "32", "abc", ".5", "-3"} {
		if _, ok := parsePayDay(in); ok {
			t.Errorf("parsePayDay(%q) must fail", in)
		}
	}
}

func TestPaymentDate(t *testing.T) {
	now := time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC)
	cases := map[time.Time]string{
		time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC): "сегодня",
		time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC): "завтра",
		time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC):   "5 января 2027",
	}
	for d, want := range cases {
		if got := paymentDate(d, now); got != want {
			t.Errorf("paymentDate(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestEditPaymentSkipKeepsValuesAndIgnoresStaleCreation(t *testing.T) {
	h := newHarness(t, "")
	a := h.addAccount("Кредит", storage.KindLoan, "RUB", -1000000)
	sa := strconv.FormatInt(a, 10)
	_ = h.b.store.Update(testUser, func(u *storage.User) error {
		u.Account(a).PaymentAmount, u.Account(a).PaymentDay = 500000, 20
		return nil
	})
	h.press(1, "a:pay:"+sa)
	// stale buttons from an old "new account" message must not hijack the edit
	h.press(1, "a:c:USD")
	h.press(1, "a:k:bank")
	h.press(1, "a:d0")
	contains(t, h.tg.last(t).text(), "устарело")
	h.press(1, "a:ps") // keep the amount
	h.type_("5")
	h.user(func(u *storage.User) {
		if len(u.Accounts) != 1 {
			t.Fatalf("accounts = %+v", u.Accounts)
		}
		if acc := u.Account(a); acc.PaymentAmount != 500000 || acc.PaymentDay != 5 {
			t.Errorf("payment = %d / %d", acc.PaymentAmount, acc.PaymentDay)
		}
	})
}

func TestLimitOnlyForCreditCardsAndDebtNotNegative(t *testing.T) {
	h := newHarness(t, "")
	loan := h.addAccount("Кредит", storage.KindLoan, "RUB", -1000000)
	h.press(1, "a:lim:"+strconv.FormatInt(loan, 10))
	if h.sessionStep() != stepIdle {
		t.Error("limit edit started on a loan")
	}
	card := h.addAccount("Кредитка", storage.KindCredit, "RUB", 0)
	sc := strconv.FormatInt(card, 10)
	h.press(1, "a:lim:"+sc)
	h.type_("0")
	contains(t, h.tg.last(t).text(), "не может быть")
	h.press(1, "a:adj:"+sc)
	h.type_("-100")
	contains(t, h.tg.last(t).text(), "не может быть отрицательным")
	if got := h.balance(card); got != 0 {
		t.Errorf("balance = %d", got)
	}
}

func TestBalanceSeparatesDebts(t *testing.T) {
	h := newHarness(t, ratesServer(t))
	h.addAccount("Rub", storage.KindBank, "RUB", 900000)
	h.addAccount("Usd", storage.KindBank, "USD", 10000) // 100 USD = 9000 RUB
	h.addAccount("Кредитка", storage.KindCredit, "RUB", -300000)
	h.type_(btnBalance)
	txt := h.tg.last(t).text()
	byCur := txt[strings.Index(txt, "По валютам"):strings.Index(txt, "Долги")]
	contains(t, byCur, money.Format(900000, "RUB")) // own money only, the debt is not subtracted
	contains(t, txt, "<b>Долги</b>\n"+money.Format(300000, "RUB"))
	contains(t, txt, "Всего ≈ <b>"+money.Format(1800000, "RUB"))
	contains(t, txt, "За вычетом долгов ≈ <b>"+money.Format(1500000, "RUB"))
}

func TestBalanceDebtsInBaseCurrencyOnly(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Rub", storage.KindBank, "RUB", 900000)
	h.addAccount("Ипотека", storage.KindLoan, "RUB", -500000)
	h.type_(btnBalance)
	txt := h.tg.last(t).text()
	if strings.Contains(txt, "По валютам") {
		t.Error("single own account must not get a per-currency section")
	}
	contains(t, txt, "Всего <b>"+money.Format(900000, "RUB"))
	contains(t, txt, "За вычетом долгов <b>"+money.Format(400000, "RUB"))
}

// --- planned income ---

func TestPlanWithoutSalaryOffersSetup(t *testing.T) {
	h := newHarness(t, "")
	h.type_(btnPlan)
	last := h.tg.last(t)
	contains(t, last.text(), "Прогноз")
	if !last.hasButton("p:s") {
		t.Errorf("no salary setup button: %v", last.buttons())
	}
}

func TestSetupSalaryAndForecast(t *testing.T) {
	h := newHarness(t, ratesServer(t))
	acc := h.addAccount("Тинькофф", storage.KindBank, "RUB", 1000000)
	h.addAccount("Кредитка", storage.KindCredit, "RUB", -500000)

	h.type_(btnPlan)
	h.pressLast("p:s")
	if h.tg.last(t).hasButton("p:sa:2") {
		t.Error("a credit card must not be offered for the salary")
	}
	h.pressLast(fmt.Sprintf("p:sa:%d", acc))
	h.type_("150 000")
	h.type_("20")
	h.type_("5")

	var sal *storage.Salary
	h.user(func(u *storage.User) { sal = u.Salary })
	if sal == nil || *sal != (storage.Salary{AccountID: acc, Currency: "RUB", Amount: 15000000, AdvanceDay: 20, PayDay: 5}) {
		t.Fatalf("salary = %+v", sal)
	}
	text := h.tg.last(t).text()
	contains(t, text, "✅ Зарплата сохранена")
	contains(t, text, "Аванс 20-го, зарплата 5-го")
	contains(t, text, "Сейчас на счетах: <b>10\u00a0000\u00a0₽</b>") // debts are not counted
	contains(t, text, "Будет к")
	if !strings.Contains(text, "аванс за") && !strings.Contains(text, "зарплата за") {
		t.Errorf("no payments in %q", text)
	}
}

func TestSalaryWithoutAdvanceAndDelete(t *testing.T) {
	h := newHarness(t, "")
	acc := h.addAccount("Карта", storage.KindBank, "RUB", 0)
	h.type_(btnPlan)
	h.pressLast("p:s")
	h.pressLast(fmt.Sprintf("p:sa:%d", acc))
	h.type_("100000")
	h.pressLast("p:na")
	h.type_("10")
	h.user(func(u *storage.User) {
		if u.Salary == nil || u.Salary.AdvanceDay != 0 || u.Salary.PayDay != 10 {
			t.Errorf("salary = %+v", u.Salary)
		}
	})
	contains(t, h.tg.last(t).text(), "Выплата 10-го, без аванса")

	h.pressLast("p:s")
	h.pressLast("p:sd")
	h.user(func(u *storage.User) {
		if u.Salary != nil {
			t.Errorf("salary not deleted: %+v", u.Salary)
		}
	})
}

func TestSalaryBadInput(t *testing.T) {
	h := newHarness(t, "")
	acc := h.addAccount("Карта", storage.KindBank, "RUB", 0)
	h.press(1, fmt.Sprintf("p:sa:%d", acc))
	h.type_("много")
	contains(t, h.tg.last(t).text(), "Не понял сумму")
	h.type_("100000")
	h.type_("40")
	contains(t, h.tg.last(t).text(), "от 1 до 31")
	h.press(1, "p:na")
	h.press(1, "p:na") // stale: the advance step is over
	contains(t, h.tg.last(t).text(), "устарело")
}

func TestAddAndDeleteVacation(t *testing.T) {
	h := newHarness(t, "")
	acc := h.addAccount("Карта", storage.KindBank, "RUB", 0)
	_ = h.b.store.Update(testUser, func(u *storage.User) error {
		u.Salary = &storage.Salary{AccountID: acc, Currency: "RUB", Amount: 10000000, AdvanceDay: 20, PayDay: 5}
		return nil
	})
	start := time.Now().UTC().AddDate(0, 1, 0)
	h.press(1, "p:va")
	h.type_(start.Format("02.01.2006"))
	h.type_("14")

	var vacs []storage.Vacation
	h.user(func(u *storage.User) { vacs = append(vacs, u.Vacations...) })
	if len(vacs) != 1 || !vacs[0].Start.Equal(civilDate(start)) || vacs[0].End.Before(vacs[0].Start.AddDate(0, 0, 13)) {
		t.Fatalf("vacations = %+v", vacs)
	}
	text := h.tg.last(t).text()
	contains(t, text, "✅ Отпуск добавлен")
	contains(t, text, "Отпускные ≈")

	// An overlapping vacation is rejected.
	h.press(1, "p:va")
	h.type_(start.AddDate(0, 0, 3).Format("02.01.2006"))
	h.type_("3")
	contains(t, h.tg.last(t).text(), "пересекается")

	h.press(1, fmt.Sprintf("p:vd:%d", vacs[0].ID))
	h.user(func(u *storage.User) {
		if len(u.Vacations) != 0 {
			t.Errorf("vacation not deleted: %+v", u.Vacations)
		}
	})
}

func TestForecastToDate(t *testing.T) {
	h := newHarness(t, "")
	acc := h.addAccount("Карта", storage.KindBank, "RUB", 500000)
	_ = h.b.store.Update(testUser, func(u *storage.User) error {
		u.Salary = &storage.Salary{AccountID: acc, Currency: "RUB", Amount: 10000000, AdvanceDay: 20, PayDay: 5}
		return nil
	})
	h.press(1, "p:d")
	h.type_("вчера")
	contains(t, h.tg.last(t).text(), "Введите дату")
	until := time.Now().UTC().AddDate(0, 3, 0)
	h.type_(until.Format("02.01.2006"))
	text := h.tg.last(t).text()
	contains(t, text, "Прогноз на")
	contains(t, text, "Сейчас на счетах: <b>5\u00a0000\u00a0₽</b>")
	contains(t, text, "Будет к")
}

func TestParseVacEnd(t *testing.T) {
	start := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"14", "2027-01-18", true}, // January holidays extend the vacation
		{"14 дн", "2027-01-18", true},
		{"3", "2026-12-30", true},
		{"10.01", "2027-01-10", true},
		{"27.12.2026", "", false}, // before the start
		{"0", "", false},
		{"абв", "", false},
	}
	for _, c := range cases {
		got, ok := parseVacEnd(c.in, start)
		if ok != c.ok || (ok && got.Format("2006-01-02") != c.want) {
			t.Errorf("parseVacEnd(%q) = %s, %v; want %s, %v", c.in, got.Format("2006-01-02"), ok, c.want, c.ok)
		}
	}
}

func TestTodaysPaymentHiddenOnlyByMatchingIncome(t *testing.T) {
	today := civilDate(time.Now().UTC())
	d := planData{
		salary: &storage.Salary{Currency: "RUB", Amount: 10000000, PayDay: today.Day()},
	}
	// Without an advance the payment of 100 000 ₽ is due today unless today is a day off.
	ps, _ := d.upcoming(today, today)
	if len(ps) == 0 {
		t.Skip("today is a day off, no payment is due")
	}
	amount := ps[0].Amount

	d.todayIn = []int64{150000} // a side job, not the salary
	if ps, received := d.upcoming(today, today); len(ps) != 1 || received {
		t.Errorf("an unrelated income hid the payment: %+v, %v", ps, received)
	}
	d.todayIn = []int64{150000, amount * 9 / 10}
	if ps, received := d.upcoming(today, today); len(ps) != 0 || !received {
		t.Errorf("the recorded salary was not matched: %+v, %v", ps, received)
	}
}

func TestPlannedExpensesInForecast(t *testing.T) {
	today := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)
	until := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	loan := storage.Account{ID: 5, Name: "Ипотека", Kind: storage.KindLoan, Currency: "RUB", PaymentAmount: 3000000, PaymentDay: 15}
	card := storage.Account{ID: 6, Name: "Кредитка", Kind: storage.KindCredit, Currency: "RUB",
		MinPayment: 300000, MinPaymentDue: time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)}
	d := planData{
		base: "RUB",
		expenses: []storage.PlannedExpense{
			{ID: 1, Name: "Аренда", Amount: 4000000, Currency: "RUB", Day: 31}, // the last day in November
			{ID: 2, Name: "Билеты", Amount: 6000000, Currency: "RUB", Date: time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)},
			{ID: 3, Name: "Старое", Amount: 100, Currency: "RUB", Date: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)},
		},
		debts: []debtPlan{
			{acc: loan, balance: -4000000}, // only 40 000 ₽ left: the second payment is 10 000 ₽
			{acc: card, balance: -1000000, paid: 100000},
		},
	}
	evs, paid := d.plannedExpenses(today, until)
	if paid {
		t.Error("nothing was recorded today")
	}
	type want struct {
		date   string
		amount int64
	}
	got := map[want]bool{}
	for _, e := range evs {
		got[want{e.date.Format("2006-01-02"), e.amount}] = true
	}
	for _, w := range []want{
		{"2026-11-30", -4000000},
		{"2026-12-31", -4000000},
		{"2026-12-25", -6000000},
		{"2026-12-15", -3000000},
		{"2027-01-15", 0}, // out of range, must not appear
	} {
		if w.amount != 0 && !got[w] {
			t.Errorf("missing %+v in %+v", w, evs)
		}
	}
	if !got[want{"2026-11-21", -200000}] {
		t.Errorf("overdue minimum payment (3 000 − 1 000 paid) not moved to today: %+v", evs)
	}
	if len(evs) != 5 {
		t.Errorf("got %d expenses, want 5 (loan payment for 15 November is past): %+v", len(evs), evs)
	}

	// The loan stops once repaid.
	d.debts[0].balance = -1000000
	d.expenses, d.debts = nil, d.debts[:1]
	today = time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	evs, _ = d.plannedExpenses(today, until)
	if len(evs) != 1 || evs[0].amount != -1000000 {
		t.Errorf("loan payments = %+v, want a single 10 000 ₽", evs)
	}

	// An expense recorded today hides the planned one.
	d = planData{expenses: []storage.PlannedExpense{{ID: 1, Name: "Аренда", Amount: 4000000, Currency: "RUB", Day: 10}},
		todayOut: []amountIn{{4000000, "USD"}, {3900000, "RUB"}}}
	evs, paid = d.plannedExpenses(today, until)
	if !paid || len(evs) != 1 || evs[0].date.Day() != 10 || evs[0].date.Month() != time.December {
		t.Errorf("today's rent not matched: %+v, %v", evs, paid)
	}
}

func TestAddPlannedExpenseAndForecast(t *testing.T) {
	h := newHarness(t, "")
	acc := h.addAccount("Карта", storage.KindBank, "RUB", 10000000)
	_ = h.b.store.Update(testUser, func(u *storage.User) error {
		u.Salary = &storage.Salary{AccountID: acc, Currency: "RUB", Amount: 10000000, AdvanceDay: 20, PayDay: 5}
		return nil
	})
	h.press(1, "p:e")
	h.pressLast("p:ea")
	h.type_("Аренда <b>")
	h.type_("40 000")
	h.type_("40")
	contains(t, h.tg.last(t).text(), "от 1 до 31")
	h.type_("10")

	var exps []storage.PlannedExpense
	h.user(func(u *storage.User) { exps = slices.Clone(u.PlannedExpenses) })
	if len(exps) != 1 || exps[0] != (storage.PlannedExpense{ID: exps[0].ID, Name: "Аренда <b>", Amount: 4000000, Currency: "RUB", Day: 10}) {
		t.Fatalf("expenses = %+v", exps)
	}
	text := h.tg.last(t).text()
	contains(t, text, "✅ Добавлено: Аренда &lt;b&gt;")
	contains(t, text, "каждый месяц 10-го")

	// A one-off expense in another currency.
	h.pressLast("p:ea")
	h.type_("Билеты")
	h.type_("500$")
	h.type_(time.Now().UTC().AddDate(0, 0, 10).Format("02.01.2006"))
	h.user(func(u *storage.User) { exps = slices.Clone(u.PlannedExpenses) })
	if len(exps) != 2 || exps[1].Currency != "USD" || exps[1].Day != 0 || exps[1].Date.IsZero() {
		t.Fatalf("expenses = %+v", exps)
	}

	h.press(1, "p:m")
	text = h.tg.last(t).text()
	contains(t, text, "➖")
	contains(t, text, "Аренда &lt;b&gt;")
	contains(t, text, "➖ Уйдёт:")
	contains(t, text, "Билеты")
	if !h.tg.last(t).hasButton("p:e") {
		t.Error("no planned expenses button on the forecast")
	}

	h.press(1, fmt.Sprintf("p:ed:%d", exps[0].ID))
	h.user(func(u *storage.User) {
		if len(u.PlannedExpenses) != 1 {
			t.Errorf("expense not deleted: %+v", u.PlannedExpenses)
		}
	})
}

func TestForecastWithLoanOnly(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Карта", storage.KindBank, "RUB", 5000000)
	loan := h.addAccount("Ипотека", storage.KindLoan, "RUB", -100000000)
	_ = h.b.store.Update(testUser, func(u *storage.User) error {
		a := u.Account(loan)
		a.PaymentAmount, a.PaymentDay = 3000000, 15
		return nil
	})
	h.type_(btnPlan)
	text := h.tg.last(t).text()
	contains(t, text, "Зарплата не указана")
	contains(t, text, "платёж по кредиту")
	contains(t, text, "Будет к")
}

func TestLoanPaidTodayWithPartialRemainder(t *testing.T) {
	today := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	until := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	loan := storage.Account{ID: 5, Name: "Кредит", Kind: storage.KindLoan, Currency: "RUB", PaymentAmount: 3000000, PaymentDay: 15}
	// 35 000 ₽ were left, 30 000 ₽ paid today: only the last 5 000 ₽ in December remain.
	d := planData{debts: []debtPlan{{acc: loan, balance: -500000, paidToday: 3000000}}}
	evs, paid := d.plannedExpenses(today, until)
	if !paid || len(evs) != 1 || evs[0].amount != -500000 || evs[0].date.Month() != time.December {
		t.Errorf("got %+v, %v", evs, paid)
	}
}

func TestLongForecastFitsTelegramLimit(t *testing.T) {
	h := newHarness(t, "")
	acc := h.addAccount("Карта", storage.KindBank, "RUB", 100000)
	_ = h.b.store.Update(testUser, func(u *storage.User) error {
		u.Salary = &storage.Salary{AccountID: acc, Currency: "RUB", Amount: 10000000, AdvanceDay: 20, PayDay: 5}
		for i := range maxPlannedExpenses {
			u.AddPlannedExpense(storage.PlannedExpense{Name: strings.Repeat("Расход", 5), Amount: int64(100000 + i), Currency: "RUB", Day: i%28 + 1})
		}
		return nil
	})
	h.press(1, "p:d")
	h.type_(time.Now().UTC().AddDate(maxPlanYears, 0, -1).Format("02.01.2006"))
	text := h.tg.last(t).text()
	contains(t, text, "… и ещё")
	contains(t, text, "Будет к")
	if n := len([]rune(text)); n > 4096 {
		t.Errorf("message is %d characters long", n)
	}
}

// sendFile sends a document to the bot as the test user.
func (h *harness) sendFile(id string, data []byte) {
	h.tg.mu.Lock()
	if h.tg.files == nil {
		h.tg.files = map[string][]byte{}
	}
	h.tg.files[id] = data
	h.tg.mu.Unlock()
	h.upd++
	h.b.handleUpdate(h.ctx, tg.Update{UpdateID: h.upd, Message: &tg.Message{
		MessageID: int(h.upd), From: &tg.User{ID: testUser}, Chat: tg.Chat{ID: testUser, Type: "private"},
		Document: &tg.Document{FileID: id, FileName: id, FileSize: int64(len(data))},
	}})
}

func TestBackupExportAndRestore(t *testing.T) {
	h := newHarness(t, "")
	acc := h.addAccount("Карта", storage.KindBank, "RUB", 100000)

	h.press(1, "s:bkx")
	if len(h.tg.docs) != 1 || h.tg.lastToast(t) != "Файл отправлен" {
		t.Fatalf("docs = %d, toast = %q", len(h.tg.docs), h.tg.lastToast(t))
	}
	backup := h.tg.docs[0]

	h.type_("350 кофе")
	h.pressLast(h.cat(0))
	h.addAccount("Наличные", storage.KindCash, "RUB", 0)
	if len(h.txs()) != 2 {
		t.Fatalf("txs = %+v", h.txs())
	}

	h.sendFile("backup.db", backup)
	preview := h.tg.last(t)
	contains(t, preview.text(), "счетов — 1, операций — 1")
	if !preview.hasButton("s:bkr") {
		t.Fatalf("no confirm button: %v", preview.buttons())
	}
	// A button on an older message must not trigger the restore.
	h.press(1, "s:bkr")
	if len(h.txs()) != 2 {
		t.Fatal("restored from a stale button")
	}

	h.pressLast("s:bkr")
	if len(h.tg.docs) != 2 {
		t.Fatalf("no backup of the current data before the restore: %d docs", len(h.tg.docs))
	}
	if txs := h.txs(); len(txs) != 1 || h.balance(acc) != 100000 {
		t.Errorf("after restore: txs = %+v, balance = %d", txs, h.balance(acc))
	}
	h.user(func(u *storage.User) {
		if len(u.Accounts) != 1 {
			t.Errorf("accounts = %+v", u.Accounts)
		}
	})
	if h.tg.lastToast(t) != "Данные восстановлены" {
		t.Errorf("toast = %q", h.tg.lastToast(t))
	}

	// The copy made before the restore brings the newer data back.
	h.sendFile("before.db", h.tg.docs[1])
	h.pressLast("s:bkr")
	if len(h.txs()) != 2 {
		t.Errorf("txs = %+v", h.txs())
	}
}

func TestRestoreRejectsOtherFiles(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Карта", storage.KindBank, "RUB", 100000)
	h.sendFile("photo.jpg", []byte("\xff\xd8\xff not a database"))
	contains(t, h.tg.last(t).text(), "Это не резервная копия")
	h.press(1, "s:bkr")
	contains(t, h.tg.last(t).text(), "устарело")
	if len(h.txs()) != 1 {
		t.Errorf("txs = %+v", h.txs())
	}
}

func TestRestoreCancel(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Карта", storage.KindBank, "RUB", 100000)
	h.press(1, "s:bkx")
	h.type_("350 кофе")
	h.pressLast(h.cat(0))
	h.sendFile("backup.db", h.tg.docs[0])
	msg := h.tg.lastSentID()
	h.press(msg, "s:bkc")
	h.press(msg, "s:bkr")
	if len(h.txs()) != 2 {
		t.Errorf("restored after cancel: %+v", h.txs())
	}
}

func TestCustomCategoryFromQuickEntry(t *testing.T) {
	h := newHarness(t, "")
	acc := h.addAccount("Card", storage.KindBank, "RUB", 100000)
	h.type_("350 пиво  светлое")
	draft := h.tg.last(t)
	contains(t, draft.text(), "🏷 пиво светлое")
	if !draft.hasButton("d:ok") {
		t.Fatalf("buttons = %v", draft.buttons())
	}
	h.pressLast("d:ok")
	txs := h.txs()
	tx := txs[len(txs)-1]
	if tx.Category != "пиво светлое" || tx.Note != "" || h.balance(acc) != 65000 {
		t.Errorf("tx = %+v, balance = %d", tx, h.balance(acc))
	}
}

func TestTypedCategoryMatchesPreset(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Card", storage.KindBank, "RUB", 0)
	h.type_("100 ПРОДУКТЫ")
	h.pressLast("d:ok")
	tx := h.txs()[len(h.txs())-1]
	if tx.Category != "🛒 Продукты" || tx.Note != "" {
		t.Errorf("tx = %+v", tx)
	}
}

func TestRecentCustomCategories(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Card", storage.KindBank, "RUB", 0)
	h.type_("100 пиво тёмное")
	h.pressLast("d:ok")

	// the same name in another case keeps the first spelling
	h.type_("200 Пиво Тёмное")
	contains(t, h.tg.last(t).text(), "🏷 пиво тёмное")

	h.type_("300")
	cb := "d:r:" + catHash("пиво тёмное")
	if !h.tg.last(t).hasButton(cb) {
		t.Fatalf("recent category button missing: %v", h.tg.last(t).buttons())
	}
	h.pressLast(cb)
	tx := h.txs()[len(h.txs())-1]
	if tx.Category != "пиво тёмное" || tx.Amount != 30000 {
		t.Errorf("tx = %+v", tx)
	}

	h.type_("400")
	h.pressLast("d:r:wronghash")
	if len(h.txs()) != 2 {
		t.Error("recent category with wrong hash was saved")
	}
}

func TestRecentCategoriesSkipPresetsAndLimit(t *testing.T) {
	u := &storage.User{ExpenseCategories: []string{"🛒 Продукты"}}
	for i := range maxRecent + 2 {
		u.Transactions = append(u.Transactions, &storage.Transaction{Type: storage.TxExpense, Category: "c" + strconv.Itoa(i)})
	}
	u.Transactions = append(u.Transactions,
		&storage.Transaction{Type: storage.TxExpense, Category: "продукты"},
		&storage.Transaction{Type: storage.TxIncome, Category: "бонус"},
		&storage.Transaction{Type: storage.TxExpense, Category: "C7"},
	)
	got := recentCategories(u, storage.TxExpense, maxRecent)
	want := []string{"C7", "c6", "c5", "c4", "c3", "c2"}
	if !slices.Equal(got, want) {
		t.Errorf("recent = %v, want %v", got, want)
	}
}

func TestOwnCategoryButton(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Card", storage.KindBank, "RUB", 0)
	h.type_("100 кофе")
	h.pressLast("d:t")
	contains(t, h.tg.last(t).text(), "Напишите категорию")
	h.type_("  ☕ Кофейня  ")
	tx := h.txs()[len(h.txs())-1]
	if tx.Category != "☕ Кофейня" || tx.Note != "кофе" {
		t.Errorf("tx = %+v", tx)
	}
	contains(t, h.tg.last(t).text(), "☕ Кофейня")
}

func TestOwnCategoryTooLong(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Card", storage.KindBank, "RUB", 0)
	h.type_("100")
	h.pressLast("d:t")
	h.type_(strings.Repeat("я", maxCategory+1))
	contains(t, h.tg.last(t).text(), "от 1 до")
	if len(h.txs()) != 0 {
		t.Error("saved with too long category")
	}
}

func TestSaveWithoutTypedCategoryIsStale(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Card", storage.KindBank, "RUB", 0)
	h.type_("100")
	h.pressLast("d:ok")
	if len(h.txs()) != 0 {
		t.Error("saved without category")
	}
}

func TestCategoryKey(t *testing.T) {
	for in, want := range map[string]string{
		"🛒 Продукты":     "продукты",
		"  продукты  ":   "продукты",
		"🍺 Пиво  тёмное": "пиво тёмное",
		"🎉":              "",
	} {
		if got := categoryKey(in); got != want {
			t.Errorf("categoryKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEmojiOnlyTextKeptAsNote(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Card", storage.KindBank, "RUB", 0)
	h.type_("350 🍺")
	h.pressLast(h.cat(0))
	tx := h.txs()[len(h.txs())-1]
	if tx.Category != "🛒 Продукты" || tx.Note != "🍺" {
		t.Errorf("tx = %+v", tx)
	}
}

func TestLongTextIsNoteNotCategory(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Card", storage.KindBank, "RUB", 0)
	long := strings.TrimSpace(strings.Repeat("кофе ", maxCategory/5+1))
	h.type_("350 " + long)
	if h.tg.last(t).hasButton("d:ok") {
		t.Fatal("long text became a category")
	}
	h.pressLast(h.cat(1))
	tx := h.txs()[len(h.txs())-1]
	if tx.Category != "🍽 Кафе" || tx.Note != long {
		t.Errorf("tx = %+v", tx)
	}
}

func TestRecentCategoryOutsideTopStillWorks(t *testing.T) {
	h := newHarness(t, "")
	h.addAccount("Card", storage.KindBank, "RUB", 0)
	h.type_("100 старая")
	h.pressLast("d:ok")
	for i := range maxRecent {
		h.type_("1 новая" + strconv.Itoa(i))
		h.pressLast("d:ok")
	}
	h.type_("50")
	h.pressLast("d:r:" + catHash("старая"))
	if tx := h.txs()[len(h.txs())-1]; tx.Category != "старая" || tx.Amount != 5000 {
		t.Errorf("tx = %+v", tx)
	}
}
