# UpdateCoords

> **[English](#english)** · **[Русский](#russian)**

---

<a name="english"></a>

## What it does

`UpdateCoords` is a one-shot CLI utility that pulls house coordinates from the **Profitbase CRM** and writes them into a local **PostgreSQL** `properties` table.

It handles a multi-step authentication chain automatically:

```
SSO_REMEMBER_ME → bearer token → PHPSESSID → coordinates → PostgreSQL UPDATE
```

If a house has no coordinates of its own and it is the **only house in its project**, the utility falls back to the project-level coordinates.

---

## Requirements

- Go 1.21+
- PostgreSQL with a `properties` table containing `latitude` / `longitude` columns
- Access to a Profitbase tenant

---

## Configuration

Create a `.env` file next to the binary (or export the variables into your environment):

```env
PROFITBASE_BASE_URL=https://pbXXXXX.profitbase.ru
PROFITBASE_API_KEY=app-xxxxxxxxxxxxxxx
SSO_REMEMBER_ME_API_URL=https://your-store/api/ext/store?key=xxxxx
DATABASE_URL=postgresql://user:password@host:5432/dbname
```

A template is available in [`.env.example`](.env.example).

---

## Build & run

```bash
# Build
go build -o updateCoords .

# Run (reads .env automatically)
./updateCoords
```

On Windows:

```powershell
go build -o updateCoords.exe .
.\updateCoords.exe
```

---

## Output

Each house produces one log line:

| Prefix | Meaning |
|--------|---------|
| `UPD` | Coordinates written to the database |
| `SKIP` | Row exists, coordinates already match |
| `NOTFOUND` | No row with this project name in `properties` |
| `FALLBACK` | House had no coordinates — used project-level coordinates |
| `ERR [PB]` | Profitbase request failed |
| `ERR [DB]` | Database write failed |

A summary is printed at the end:

```
total houses:       42
updated:            38
unchanged:          3
profitbase errors:  1
database errors:    0
elapsed:            14.2s
```

---

## Notes

- Requests to Profitbase are **serialized** (one at a time) to avoid session invalidation. Concurrency applies only to database writes.
- The utility retries the full SSO flow up to **5 times** before giving up.
- `.env` values are overwritten by variables already present in the environment — put real secrets in the environment in production, not in `.env`.

---
---

<a name="russian"></a>

## Что делает

`UpdateCoords` — одноразовая CLI-утилита, которая забирает координаты домов из **Profitbase CRM** и записывает их в таблицу `properties` локальной **PostgreSQL**-базы.

Цепочка авторизации выполняется автоматически:

```
SSO_REMEMBER_ME → bearer token → PHPSESSID → координаты → UPDATE в PostgreSQL
```

Если у дома нет собственных координат и он **единственный в своём проекте**, утилита берёт координаты на уровне проекта.

---

## Требования

- Go 1.21+
- PostgreSQL с таблицей `properties`, содержащей колонки `latitude` / `longitude`
- Доступ к тенанту Profitbase

---

## Настройка

Создайте файл `.env` рядом с бинарником (или экспортируйте переменные в окружение):

```env
PROFITBASE_BASE_URL=https://pbXXXXX.profitbase.ru
PROFITBASE_API_KEY=app-xxxxxxxxxxxxxxx
SSO_REMEMBER_ME_API_URL=https://your-store/api/ext/store?key=xxxxx
DATABASE_URL=postgresql://user:password@host:5432/dbname
```

Шаблон — в файле [`.env.example`](.env.example).

---

## Сборка и запуск

```bash
# Сборка
go build -o updateCoords .

# Запуск (.env читается автоматически)
./updateCoords
```

На Windows:

```powershell
go build -o updateCoords.exe .
.\updateCoords.exe
```

---

## Вывод

По каждому дому печатается одна строка:

| Префикс | Значение |
|---------|----------|
| `UPD` | Координаты записаны в базу |
| `SKIP` | Строка есть, координаты уже совпадают |
| `NOTFOUND` | Строки с таким названием проекта нет в `properties` |
| `FALLBACK` | У дома не было координат — взяты координаты проекта |
| `ERR [PB]` | Ошибка запроса к Profitbase |
| `ERR [DB]` | Ошибка записи в базу |

В конце — итоговая сводка:

```
total houses:       42
updated:            38
unchanged:          3
profitbase errors:  1
database errors:    0
elapsed:            14.2s
```

---

## Примечания

- Запросы к Profitbase **сериализованы** (по одному), чтобы не инвалидировать сессию. Параллелизм работает только на уровне записи в БД.
- Утилита повторяет полный SSO-флоу до **5 раз** перед отказом.
- Значения из `.env` перезаписываются переменными, уже присутствующими в окружении — в продакшне используйте переменные окружения, а не `.env`.
