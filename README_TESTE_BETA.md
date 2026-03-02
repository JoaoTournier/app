# CS2 Product API - Roteiro de Teste Beta (v1)

Este documento e um passo a passo pratico para subir e validar a primeira versao beta localmente.

## 1) Pre-requisitos

- Go instalado.
- PostgreSQL 16 instalado.
- Banco `cs2_analytics` criado.
- Pasta do projeto: `/Users/joaotournier/Documents/app`

Se `psql` nao for encontrado:

```bash
echo 'export PATH="/opt/homebrew/opt/postgresql@16/bin:$PATH"' >> ~/.zshrc
source ~/.zshrc
```

## 2) Subir aplicacao (2 terminais)

Terminal 1 (API):

```bash
cd "/Users/joaotournier/Documents/app"
APP_DB_DRIVER=postgres APP_DB_DSN="postgres://localhost:5432/cs2_analytics?sslmode=disable" GOCACHE=/tmp/gocache go run -tags postgres ./cmd/api
```

Terminal 2 (Worker):

```bash
cd "/Users/joaotournier/Documents/app"
APP_DB_DRIVER=postgres APP_DB_DSN="postgres://localhost:5432/cs2_analytics?sslmode=disable" GOCACHE=/tmp/gocache go run -tags postgres ./cmd/worker
```

Healthcheck (terminal livre):

```bash
curl -s http://localhost:8080/healthz
```

Esperado: `{"status":"ok","app":"cs2-product-api"}`

## 3) Login e token

```bash
curl -s -X POST "http://localhost:8080/v1/auth/login" \
  -H "Content-Type: application/json" \
  -d '{"email":"admin@local","password":"admin123"}'
```

Copie o campo `token` para usar nos proximos comandos.

## 4) Smoke test funcional (minimo)

1. Criar sessao:

```bash
curl -s -X POST "http://localhost:8080/v1/teams/1/sessions" \
  -H "Authorization: Bearer SEU_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"kind":"practice","title":"Teste Beta","starts_at":"2026-03-01T18:00:00Z","ends_at":"2026-03-01T20:00:00Z"}'
```

2. Ver jobs:

```bash
curl -s "http://localhost:8080/v1/teams/1/jobs?limit=20" \
  -H "Authorization: Bearer SEU_TOKEN"
```

3. Ver resumo de jobs:

```bash
curl -s "http://localhost:8080/v1/teams/1/jobs/summary" \
  -H "Authorization: Bearer SEU_TOKEN"
```

## 5) Fluxo de demos (scan + ingest)

1. Configurar pasta de demos do time:

```bash
curl -s -X PATCH "http://localhost:8080/v1/teams/1/settings" \
  -H "Authorization: Bearer SEU_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"demos_path":"/Users/joaotournier/Documents/app"}'
```

2. Escanear demos:

```bash
curl -s -X POST "http://localhost:8080/v1/teams/1/demos/scan" \
  -H "Authorization: Bearer SEU_TOKEN"
```

3. Listar demos detectadas:

```bash
curl -s "http://localhost:8080/v1/teams/1/demos/detected" \
  -H "Authorization: Bearer SEU_TOKEN"
```

4. Enfileirar ingest (trocar `SOURCE_ID`):

```bash
curl -s -X POST "http://localhost:8080/v1/teams/1/demos/SOURCE_ID/ingest" \
  -H "Authorization: Bearer SEU_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"match_type":"practice"}'
```

## 6) Google Calendar - modo mock (recomendado para beta local)

Com o worker sem `APP_GOOGLE_REAL_SYNC=true`, o sync usa mock.

```bash
curl -s -X POST "http://localhost:8080/v1/teams/1/integrations/google/sync" \
  -H "Authorization: Bearer SEU_TOKEN"
```

Esperado no log do worker: `google sync mock done ...`

## 7) Google Calendar - modo real (opcional)

Suba o worker com:

```bash
APP_DB_DRIVER=postgres \
APP_DB_DSN="postgres://localhost:5432/cs2_analytics?sslmode=disable" \
APP_GOOGLE_REAL_SYNC=true \
APP_GOOGLE_CLIENT_ID="SEU_CLIENT_ID" \
APP_GOOGLE_CLIENT_SECRET="SEU_CLIENT_SECRET" \
GOCACHE=/tmp/gocache \
go run -tags postgres ./cmd/worker
```

Conectar token:

```bash
curl -s -X POST "http://localhost:8080/v1/teams/1/integrations/google/connect" \
  -H "Authorization: Bearer SEU_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"access_token":"ACCESS_TOKEN","refresh_token":"REFRESH_TOKEN","expires_at":"2026-03-01T19:00:00Z"}'
```

Rodar sync:

```bash
curl -s -X POST "http://localhost:8080/v1/teams/1/integrations/google/sync" \
  -H "Authorization: Bearer SEU_TOKEN"
```

Se veio erro `404 Not Found` no upsert, limpar links mock antigos no `psql`:

```sql
DELETE FROM session_links WHERE source = 'google_calendar';
```

## 8) Roles/permissoes para validar

- `viewer`: leitura.
- `coach`/`analyst`: leitura + operacoes tecnicas especificas.
- `manager`: cria/edita sessao, integrações, jobs de controle.
- `owner`: tudo + administracao mais sensivel.

## 9) Problemas comuns

- `zsh: command not found: psql`:
  - ajuste `PATH` do PostgreSQL.
- `forbidden`:
  - token valido, mas role insuficiente para rota.
- `unauthorized`:
  - token expirado/errado.
- `invalid_client` no Google:
  - `APP_GOOGLE_CLIENT_ID/SECRET` nao batem com o `refresh_token`.
- `Invalid Credentials` (401 Google):
  - `access_token` invalido/expirado ou escopo errado.

## 10) Segurança antes de beta externa

- Trocar senha de `admin@local`.
- Revogar tokens OAuth expostos em terminal/chat e gerar novos.
- Manter secrets em variaveis de ambiente (nao commitar em arquivo).

