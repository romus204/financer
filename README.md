# Financer — personal finance Telegram bot

**English** | [Русский](README.ru.md)

A personal bot for tracking money on cards, bank accounts and in cash — in any currency.
Written in Go; the only external dependency is the SQLite driver [`modernc.org/sqlite`](https://pkg.go.dev/modernc.org/sqlite) (pure Go, no CGO).

> The bot's interface is in Russian.

## Features

- **Account types**: 💳 card / bank account, 💵 cash, 💸 credit card and 🧾 loan, each in its own currency (RUB, USD, EUR, KZT, … or any code, e.g. `USDT`).
- **Credit cards and loans**: the current debt and the available amount. A credit card also keeps the date by which the whole debt must be repaid (grace period end) and the minimum payment with its due date, entered whenever a new bank statement arrives; transfers to the card after that count towards the minimum payment. A loan keeps the monthly payment amount and day. Purchases on a credit card are ordinary expenses from it, repayments are transfers to it; upcoming and overdue payments are listed on the balance screen.
- **Quick entry in a single message**:
  - `350 кофе` — an expense from the main account;
  - `+50000 зарплата` — income;
  - `20$ такси`, `15 eur обед`, `5000 тг` — the account is picked by currency.

  The text after the amount is the category, and it can be anything: `350 пиво тёмное` is filed under "пиво тёмное" even if there is no such category in the settings. Text that matches a preset (`350 продукты` → "🛒 Продукты") uses the preset. The draft also shows buttons for the presets and your recently used custom categories; if you pick another category, the typed text becomes the note. On the same screen you can switch the account and add a note.
- **Transfers** between your own accounts: cash withdrawals, card top-ups, currency exchange. If the currencies differ, the bot asks how much was received and suggests the amount at the current rate.
- **Balance**: per-account balances, totals per currency and a grand total in the main currency at the current rate.
- **History** with pagination and daily totals, overall or per account; any transaction can be opened and deleted.
- **Monthly report**: income, expenses and a per-category breakdown with percentages.
- **📈 Forecast: planned income and expenses**: enter your monthly take-home salary, the account it arrives to and the days of the advance and the salary. The bot splits the month into the advance (days 1–15) and the salary (the rest) in proportion to the working days of the Russian production calendar, moves payments falling on a day off to the working day before, and shows the upcoming payments together with planned expenses and a running total of your money — until the end of the next month or any date you enter; the lowest point is highlighted, so a cash gap is visible in advance. Planned expenses are monthly (rent, subscriptions) or one-off on a date, in any currency; loan payments and credit card minimum payments are included automatically. An income or expense already recorded today with about the planned amount is not counted twice. Vacations reduce the worked days, and the vacation pay (salary / 29.3 × vacation days without public holidays) arrives three days before the vacation. Government day-off transfers are built in for 2025–2027; for later years the standard rule is used (a holiday on a weekend moves to the next working day), so `internal/workcal` needs updating once a new decree is out.
- **Balance adjustment**: enter the actual balance and the difference is recorded as a separate transaction.
- **↩️ Undo** right after every entry.
- **Settings**: main currency, preset expense and income categories for quick picking, CSV export (opens in Excel), backup and restore: the bot sends a file with all your data, and sending that file back restores it.

## Getting started

1. Create a bot with [@BotFather](https://t.me/BotFather) and get a token.
2. Copy `.env.example` to `.env` and fill it in:

   ```env
   TELEGRAM_TOKEN=123456:ABC...
   ALLOWED_USER_IDS=123456789
   TIMEZONE=Europe/Moscow
   ```

   To find your Telegram ID, message the bot without access: it will reply with your ID.
3. Build and run:

   ```sh
   go mod tidy        # fetches the SQLite driver
   go build -o financer .
   ./financer
   ```

### Docker

```sh
go mod tidy                     # once: go.sum is required to build the image
docker compose up -d --build
docker compose logs -f
```

The image builds a static binary on top of `distroless/static` and runs as non-root. Data lives in the `financer-data` volume (`/data/financer.db`).
Backups: `docker compose exec financer` won't work (the image has no shell), so copy the volume file with the container stopped, or run `sqlite3 financer.db ".backup backup.db"` on the host.

### systemd server

```sh
./deploy/deploy.sh                 # host is taken from $DEPLOY_HOST or the first argument
./deploy/deploy.sh myserver --env  # another host; --env re-uploads the local .env
```

The script works both on a fresh server and for updates. It:
- creates the `financer` user;
- creates the `/opt/financer` and `/opt/financer/data` directories;
- uploads `.env` on the first deploy;
- backs up the database before updating (the last 10 backups are kept);
- installs the systemd unit and checks that the service has started.

Requires root or passwordless `sudo` on the server.

Environment variables take precedence over `.env`.

| Variable           | Default                                 | Description                                  |
|--------------------|-----------------------------------------|----------------------------------------------|
| `TELEGRAM_TOKEN`   | —                                       | Bot token (required)                         |
| `ALLOWED_USER_IDS` | —                                       | Comma-separated IDs of allowed users         |
| `DATA_FILE`        | `data/financer.db`                      | SQLite database                              |
| `LEGACY_JSON`      | `<DATA_FILE dir>/financer.json`         | Legacy JSON file for a one-time import       |
| `TIMEZONE`         | system                                  | Time zone for dates and reports              |
| `RATES_URL`        | `https://open.er-api.com/v6/latest/USD` | Exchange rate source; `off` disables conversion |

## Architecture

```
main.go               configuration and startup
internal/tg           minimal Telegram Bot API client (long polling)
internal/bot          dialogs, menus, screens
internal/storage      data model and SQLite storage
internal/money        parsing and formatting of amounts and currencies
internal/rates        cached exchange rates
```

- Amounts are stored as integers in hundredths, no floats.
- Balances are not stored but computed from transactions, so deleting or undoing a transaction always yields a correct balance.
- Data is stored in SQLite (WAL mode). Every change is written in a single transaction, and if a write fails the in-memory state is reloaded from the database. The database file is created with `0600` permissions and its directory with `0700`.
- If a `financer.json` from the legacy version sits next to the database, its data is migrated into the empty database on first start and the file is renamed to `financer.json.imported`.
- The bot works only in private chats and only for users listed in `ALLOWED_USER_IDS`. Each user has their own data.
- Exchange rates are used only for converting totals and for the exchange hint. Only the rate list request goes to the external service — none of your data.
