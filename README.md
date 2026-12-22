<img src="static/logo.svg" alt="" width="240">

# MlsKS

A web app that keeps track of what people owe at an event: snacks, drinks, sauna, lunches and
shared expenses. It replaces the sheet of paper next to the candy.

- People buy by tapping an item or by scanning a QR code with their phone.
- Admins create accounts, record payments and print the QR codes.
- Written in Go with PostgreSQL. No JavaScript, one small program to run.
- The user interface is in Czech. This README gives the Czech names of pages and buttons in bold.

The original brief is in [description.md](description.md).

## Set up on a server

You need a Linux server with [Docker](https://docs.docker.com/engine/install/) including the
Compose plugin (`docker compose version` should work), and a domain name that points to the server.
PostgreSQL runs in Docker too, so there is nothing to install for it.

### 1. Get the code and make your own configuration

```sh
git clone <address of this repository> mlsks
cd mlsks
cp .env.example .env
cp -r data.example data
chmod 600 .env
```

These are the files you need. The commands above create the first four; you edit them in the next step.

| File | Needed | What it is for |
| --- | --- | --- |
| `.env` | yes | Address, passwords, first admin and mail server |
| `data/prices.json` | yes | Items of Mlsník, drinks, and the prices of sauna and lunch |
| `data/lunches.json` | yes | Lunches to book; `[]` if there are none |
| `data/printers.json` | no | Bluetooth label printers |
| `docker-compose.yml`, `Dockerfile` | yes | Come with the code and work as they are |

The app does not start without the two required files in `data/`. The image is built from the source
code, so keep the whole repository on the server, not just these files.

`.env` and `data/` are yours: git ignores them, so updates do not overwrite them.

### 2. Fill in `.env`

| Setting | Meaning |
| --- | --- |
| `BASE_URL` | Public address, such as `https://mlsks.example.org`. It becomes part of the QR codes, so decide on it before you print them. |
| `TZ` | Time zone, `Europe/Prague` by default. |
| `POSTGRES_PASSWORD` | Password of the database. Generate it with `openssl rand -hex 24`. |
| `ADMIN_NAME`, `ADMIN_EMAIL`, `ADMIN_PASSWORD` | The first admin, created at the first start. The password needs at least 8 characters. |
| `SMTP_HOST`, `SMTP_PORT`, `SMTP_USER`, `SMTP_PASSWORD`, `SMTP_FROM` | Mail server that sends new users their password. |

Put values with special characters in single quotes, for example `SMTP_PASSWORD='pa$$word'`.

**Set up the mail server before you create accounts.** Without `SMTP_HOST`, the mails, including the
passwords in them, are written to the app's log instead.

Then put your prices and lunches in `data/`, see [below](#what-you-edit-in-data). Delete
`data/printers.json` if you have no label printer.

### 3. Start it

```sh
docker compose up -d --build
docker compose logs app
```

The log should end with `listening on :8080`. The database tables are created automatically, and the
data is kept in the Docker volume `db`.

Once you can log in, you can delete the `ADMIN_` lines from `.env`.

### 4. Add HTTPS

The app listens only on `127.0.0.1:8080`, so it needs a reverse proxy for the outside world. The
easiest is [Caddy](https://caddyserver.com/docs/install), which gets the certificate by itself.
This is the whole `/etc/caddy/Caddyfile`:

```
mlsks.example.org {
	reverse_proxy 127.0.0.1:8080
}
```

Then run `sudo systemctl reload caddy`. With nginx, pass on the original host name:

```nginx
location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_set_header Host $host;
    proxy_read_timeout 300s;
}
```

Open your address, log in as the admin, and create accounts and print the QR codes in **Admin**.

### Everyday operation

Update to a new version (make a backup first):

```sh
git pull
docker compose up -d --build
```

Back up the database, and restore it into a new, empty installation:

```sh
docker compose exec -T db pg_dump -U mlsks -Fc mlsks > mlsks.dump

docker compose up -d db
docker compose exec -T db pg_restore -U mlsks -d mlsks < mlsks.dump
docker compose up -d --build
```

A backup contains names, emails and password hashes, so keep it private. Back up `.env` and `data/` as well.

After a change in `.env`, run `docker compose up -d`. `POSTGRES_PASSWORD` is only used when the
database is created; to change it later, run `ALTER USER mlsks PASSWORD '...'` in
`docker compose exec db psql -U mlsks` too.

`docker compose down` stops everything and keeps the data. **With `-v` it deletes the database.**

### With a PostgreSQL server you already have

The app needs version 14 or newer and a database it owns:

```sh
sudo -u postgres createuser --pwprompt mlsks
sudo -u postgres createdb --owner mlsks mlsks
```

Then run the app without Compose, with the address of the database in `DATABASE_URL`:

```sh
docker build -t mlsks .
docker run -d --name mlsks --restart unless-stopped --network host \
  --env-file .env -e LISTEN=127.0.0.1:8080 \
  -e DATABASE_URL='postgres://mlsks:PASSWORD@localhost:5432/mlsks' \
  -v "$PWD/data:/data:ro" mlsks
```

Unlike Compose, `docker run --env-file` takes the values literally, so leave out the quotes.

## Run from source

With Go 1.26 or newer and a local PostgreSQL:

```sh
cp -r data.example data
createdb mlsks
DATABASE_URL=postgres:///mlsks ADMIN_EMAIL=me@example.org ADMIN_PASSWORD=something-long go run .
```

Then open http://localhost:8080. Besides the settings above there are `LISTEN` (default `:8080`) and
`DATA_DIR` (default `data`).

## What you edit in `data/`

Changes apply immediately, without a restart. If a file is broken, the app logs the
problem and keeps using the last good version.

- `prices.json`: items of Mlsník, the drinks, sauna per hour, lunch. The `code` of a drink is
  part of its QR code, so do not change it after printing.
- `lunches.json`: `name`, `cook`, `book_until`. The deadline is `2027-01-11 18:00`, or
  `2027-01-11` for the end of that day. Bookings belong to the name and deadline together. To be
  able to change those later, give the lunch its own `"id"` before people book it.
- `printers.json`: name and Bluetooth address of the label printers. Optional.

The logo and icons are in `static/` and need a rebuild when changed. `logo.svg` has a white outline, so it works
on dark backgrounds too; in `favicon.svg` the outline is thicker, because icons are small.

## How it behaves

- **Balance**: negative means the person owes money. A database trigger updates it with every
  transaction. When someone pays you, add it on their page in **Admin → Uživatelé**.
- **QR codes**: print them from **Admin → QR kódy**. Scanning buys at once. Someone who is logged
  out logs in first and the purchase follows. Purchases can be undone for 10 minutes.
- **Arrival and departure**: scan the codes at the door or use the button on the home page. The
  latest times are on the user, every single one is in the transactions. **Admin → Uživatelé**
  shows who is here now. Wrong times can be corrected in **Účet** (account) or by an admin.
- **Label printers** (S1, 48 mm, continuous paper): **Admin → QR kódy** prints on them over Bluetooth.
  This needs Linux, and the printer must be paired with the computer where MlsKS runs. If the app runs
  elsewhere, use **Stáhnout štítek** (download label) and print the picture from a computer near the printer. In Docker,
  Bluetooth only works with host networking, which is how the `docker run` example above starts it. Darkness and speed are constants in `printer.go`.
- **Sauna**: the entry code opens an empty transaction, the exit code fills in the price for the
  exact time, but never for more than 2 hours (`saunaCap` in `money.go`).
- **Split**: the payer gets the whole amount as credit and everyone taking part, including the
  payer, is charged their share. The payer can undo it for 10 minutes.
- **Dark mode** follows the device. **Účet → Vzhled** changes it for the current device.
- **Removed users** cannot log in and disappear from lists, but their transactions stay.
  People can remove their own account only with a zero balance.

## Tests

```sh
TEST_DATABASE_URL=postgres:///some_database go test -race ./...
```

Each test makes its own temporary schema. Without the variable, tests that need the database are skipped.

## License

[GNU General Public License, version 3](LICENSE).
