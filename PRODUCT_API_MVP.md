# CS2 Product API - Sprint 1 (Demos)

## Rodar API

```bash
cd "/Users/joaotournier/Documents/app"
GOCACHE=/tmp/gocache go run ./cmd/api
```

## Rodar worker

```bash
cd "/Users/joaotournier/Documents/app"
GOCACHE=/tmp/gocache go run ./cmd/worker
```

## Banco (SQLite ou PostgreSQL)

- Variaveis novas:
  - `APP_DB_DRIVER=sqlite|postgres`
  - `APP_DB_PATH=/path/stats.db` (quando `sqlite`)
  - `APP_DB_DSN=postgres://...` ou `APP_DATABASE_URL=postgres://...` (quando `postgres`)
- O backend/worker agora usam dialeto dinamico e migrações separadas por banco (`internal/migrations/sql` e `internal/migrations/postgres`).
- O parser em `main.go` foi ajustado para usar o mesmo modo de conexao dinamica (`APP_DB_DRIVER`).
- No ambiente atual deste projeto, o driver PostgreSQL nao esta baixado por restricao de rede.  
  Em maquina com internet, basta adicionar driver SQL de Postgres ao build (ex.: pgx stdlib) para ativar conexao real.

## Team padrao
- `team_id = 1` (criado automaticamente no bootstrap inicial).
- usuario padrao (bootstrap):
  - email: `admin@local`
  - senha: `admin123`
  - role: `owner` no `team_id=1`
  - pode customizar via env:
    - `APP_DEFAULT_EMAIL`
    - `APP_DEFAULT_PASSWORD`

## Endpoints implementados

### Auth
`POST /v1/auth/login`

Body:

```json
{
  "email": "admin@local",
  "password": "admin123"
}
```

`POST /v1/auth/logout`

`GET /v1/auth/me`

`POST /v1/auth/change-password`

Body:

```json
{
  "current_password": "admin123",
  "new_password": "newStrongPass"
}
```

Header:

```txt
Authorization: Bearer <token>
```

`POST /v1/auth/refresh`
- renova expiracao da sessao ativa.

### Atualizar pasta de demos do time
`PATCH /v1/teams/1/settings`

Body:

```json
{
  "demos_path": "/Users/joaotournier/Documents/app",
  "timezone": "America/Sao_Paulo"
}
```

### Escanear demos na pasta configurada
`POST /v1/teams/1/demos/scan`

### Listar demos novas detectadas
`GET /v1/teams/1/demos/detected`

### Enfileirar ingestao de uma demo detectada
`POST /v1/teams/1/demos/{sourceId}/ingest`

Body opcional:

```json
{
  "session_id": 12,
  "match_type": "practice"
}
```

- `session_id` vincula a demo a uma sessao existente do time.
- `match_type` (`practice` ou `official`) alimenta filtros de dashboard.

### Dashboard - players
`GET /v1/teams/1/stats/players?from=YYYY-MM-DD&to=YYYY-MM-DD&map=de_dust2&kind=practice&side=CT&player=name&session_id=12`

### Dashboard - team summary
`GET /v1/teams/1/stats/team?from=YYYY-MM-DD&to=YYYY-MM-DD&map=de_nuke&kind=official&side=TR&session_id=12`

### Dashboard - maps
`GET /v1/teams/1/stats/maps?from=YYYY-MM-DD&to=YYYY-MM-DD&kind=practice&session_id=12`

### Sessions (agenda)
`GET /v1/teams/1/sessions?from=YYYY-MM-DD&to=YYYY-MM-DD&kind=practice`

`POST /v1/teams/1/sessions`

Body:

```json
{
  "kind": "practice",
  "title": "Treino tatico",
  "starts_at": "2026-02-26T18:00:00-03:00",
  "ends_at": "2026-02-26T21:00:00-03:00",
  "opponent": "Team X",
  "event_name": "Bootcamp",
  "map_pool": "Nuke, Mirage",
  "notes": "Foco em defaults",
  "youtube_url": "https://youtube.com/..."
}
```

`PATCH /v1/teams/1/sessions/{sessionId}`

### Google Calendar (MVP mock)
`POST /v1/teams/1/integrations/google/connect`

Body:

```json
{
  "access_token": "token",
  "refresh_token": "refresh",
  "expires_at": "2026-03-01T10:00:00Z"
}
```

`POST /v1/teams/1/integrations/google/sync`
- cria job `sync_google_calendar` para worker.
- modos de sync:
  - default (`APP_GOOGLE_REAL_SYNC` vazio/false): mock (grava `session_links` localmente).
  - real (`APP_GOOGLE_REAL_SYNC=true`): cria/atualiza eventos no Google Calendar (calendar `primary`) usando `access_token`.
- refresh de token (opcional) no modo real:
  - `APP_GOOGLE_CLIENT_ID`
  - `APP_GOOGLE_CLIENT_SECRET`
  - exige `refresh_token` salvo em `oauth_connections`.

### Jobs (monitoramento operacional)
`GET /v1/teams/1/jobs?type=ingest_demo&status=pending&limit=50`
- filtros opcionais: `type`, `status`, `limit` (max 500).
- retorno inclui `attempts`, `cancel_requested`, `run_after`, `started_at`, `finished_at`, `error_msg`.

### Jobs (resumo operacional)
`GET /v1/teams/1/jobs/summary`
- resumo geral por status: `pending`, `running`, `done`, `failed`, `canceled`, `retrying`.
- traz tambem `failure_rate` (percentual).
- inclui agregacao por tipo de job (`by_type`).

### Jobs (historico de estabilidade)
`POST /v1/teams/1/jobs/summary/snapshot`
- cria/atualiza snapshot diario (`snapshot_date = hoje`) com os indicadores operacionais.

`GET /v1/teams/1/jobs/summary/history?from=YYYY-MM-DD&to=YYYY-MM-DD&limit=30`
- lista snapshots diarios para acompanhar tendencia de falha/retry ao longo do tempo.
- worker agora agenda automaticamente `snapshot_jobs_summary` (1 por dia por time) quando ainda nao existe snapshot do dia.

### Audit logs
`GET /v1/teams/1/audit-logs?action=demo.ingest_queued&actor_user_id=1&limit=50`
- filtros opcionais: `from`, `to`, `action`, `actor_user_id`, `limit`.
- uso recomendado para rastrear operacoes sensiveis.

`GET /v1/teams/1/audit-logs/export?action=demo.ingest_queued&actor_user_id=1&limit=500`
- exporta os logs filtrados em CSV para auditoria externa.

### Jobs (requeue manual)
`POST /v1/teams/1/jobs/{jobId}/retry`
- permitido para jobs `failed` ou `done`.
- reseta `attempts` para `0`, limpa erro e volta para `pending`.
- tipos suportados: `ingest_demo`, `sync_google_calendar`, `snapshot_jobs_summary`.

### Jobs (cancelamento manual)
`POST /v1/teams/1/jobs/{jobId}/cancel`
- permitido para jobs `pending` e `running`.
- `pending`: cancela imediatamente e marca como `failed` com `canceled by user`.
- `running`: marca `cancel_requested=1`; worker finaliza como cancelado assim que concluir o ciclo atual.

### UI inicial de operacao
`GET /app`
- tela simples para salvar `demos_path`, rodar scan, listar demos detectadas, enfileirar ingestao, ver resumo de stats, criar/listar sessoes, disparar sync Google mock, monitorar jobs, ver resumo operacional, gerar snapshot diario e consultar historico, alem de retry/cancel manual.
- no painel de jobs, o app calcula tendencia (ultimos 7 dias) de `failure_rate` e `retrying` usando o historico de snapshots.

### Team members
`POST /v1/teams/1/members`

Body:

```json
{
  "email": "analyst@local",
  "full_name": "Analyst User",
  "password": "analyst123",
  "role": "analyst"
}
```

`GET /v1/teams/1/members`

`POST /v1/teams/1/members/{userId}/reset-password`

Body:

```json
{
  "new_password": "newPass123"
}
```

## Observacoes
- `scan` calcula hash SHA-256 por arquivo `.dem`.
- Se hash ja existir em `matches.demo_hash`, status vira `ignored_duplicate`.
- Worker processa `jobs.type = ingest_demo` chamando o pipeline atual (`go run main.go <demo_path>`).
- Hardening aplicado no worker/API para SQLite:
  - `PRAGMA busy_timeout = 5000`
  - `PRAGMA journal_mode = WAL`
  - `PRAGMA synchronous = NORMAL`
  - `SetMaxOpenConns(1)`
- Jobs agora tem retry automatico para erro transitorio (ex.: `SQLITE_BUSY`) com backoff exponencial ate 5 tentativas.
- Endpoints de `teams/*` agora exigem autenticacao por token e role por time:
  - leitura: `viewer+`
  - alteracoes operacionais/sessoes/integracoes/jobs mutate: `coach+` ou `manager+` conforme rota
- `POST /teams/:id/members` exige `manager+`.
- somente `owner` pode atribuir role `owner`.
- reset de senha de membro exige `manager+`.
- `manager` nao pode resetar senha de `owner` (apenas `owner`).
- reset de senha revoga sessoes ativas do usuario alvo.
- login agora tem rate-limit por cliente (bloqueio temporario apos muitas tentativas falhas).
- auditoria basica implementada para:
  - login/logout/troca de senha
  - fila de ingestao de demo
  - create/update de sessao
  - retry/cancel de job
  - create/update member e reset de senha de member
