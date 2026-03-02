# CS2 Product - Plano Tecnico Fase 1 (MVP)

## 1) Objetivo da fase
Transformar a base atual de parser e banco em um produto utilizavel por coach/manager no dia a dia, substituindo o fluxo principal de planilhas para:
- ingestao de demos;
- visao de stats em dashboard;
- agenda operacional de treino/campeonato;
- contexto centralizado por sessao (incluindo link de VOD).

## 2) Escopo do MVP (inclui / nao inclui)

### Inclui
- Autenticacao basica e multi-time (org/team/user).
- Detecao de novas demos em pasta configurada por time.
- Ingestao assicrona reaproveitando pipeline atual.
- Dashboard com filtros por periodo, mapa, treino/campeonato, player e lado.
- Cadastro e agenda de sessoes (treino/campeonato) com sincronizacao Google Calendar.
- Campo de link YouTube por sessao.

### Nao inclui (fase 2+)
- Modulo completo de documentos e envio por WhatsApp/email.
- Playbook completo com versionamento colaborativo.
- Integracoes de scout (Faceit/GamersClub) e enrich de torneios por API externa.
- Integracao com pracc.com (depende de viabilidade de API oficial).

## 3) Arquitetura recomendada

### Backend
- Linguagem: Go (mesma stack da base atual).
- Camadas:
1. `cmd/api`: servidor HTTP.
2. `cmd/worker`: jobs de ingestao e sincronizacao.
3. `internal/ingest`: encapsula codigo atual de parse/import.
4. `internal/store`: acesso SQLite.
5. `internal/auth`: sessao/JWT.
6. `internal/integrations/google`: calendar.

### Banco de dados
- Continuar com SQLite no MVP para reduzir overhead.
- Manter `stats.db` como base principal.
- Evoluir schema com tabelas de produto (usuarios, sessoes, jobs, etc).
- Migracoes versionadas em `sql/migrations`.

### Frontend
- App web (SPA) com foco em desktop primeiro e responsivo para mobile.
- Telas principais:
1. Login.
2. Home com demos novas detectadas.
3. Dashboard de stats.
4. Calendario/lista de sessoes.
5. Configuracoes de pasta de demos e Google.

### Jobs/assicrono
- Ingestao via fila em tabela `jobs`.
- Worker pega job pendente, executa ingestao incremental, atualiza status e logs.

## 4) Modelo de dados (novas tabelas MVP)

### Organizacao e acesso
- `organizations(id, name, created_at)`
- `teams(id, organization_id, name, slug, created_at)` (aproveitar tabela existente com ajuste)
- `users(id, email, password_hash, full_name, created_at)`
- `team_members(team_id, user_id, role, created_at)`  
Roles MVP: `owner`, `coach`, `manager`, `analyst`, `viewer`.

### Configuracoes
- `team_settings(team_id, demos_path, timezone, updated_at)`
- `oauth_connections(id, team_id, provider, access_token_enc, refresh_token_enc, expires_at, created_at, updated_at)`  
Provider MVP: `google_calendar`.

### Agenda e contexto
- `sessions(id, team_id, kind, title, starts_at, ends_at, opponent, event_name, map_pool, notes, youtube_url, created_by, created_at, updated_at)`  
`kind`: `practice` | `official`.
- `session_links(id, session_id, source, external_id, external_url, created_at)`  
Source MVP: `google_calendar`.

### Ingestao e observabilidade
- `demo_sources(id, team_id, file_path, file_hash, detected_at, status, error_msg)`  
Status: `detected`, `queued`, `processed`, `failed`, `ignored_duplicate`.
- `jobs(id, team_id, type, payload_json, status, attempts, run_after, started_at, finished_at, error_msg, created_at)`  
Type MVP: `ingest_demo`, `sync_google_calendar`.

### Relacao stats <-> contexto
- Adicionar em `matches`: `team_id`, `session_id`, `match_type` (`practice`/`official`), `ingested_at`.

## 5) API do MVP (v1)

### Auth
- `POST /v1/auth/login`
- `POST /v1/auth/logout`
- `GET /v1/auth/me`

### Time/config
- `GET /v1/teams/:teamId`
- `PATCH /v1/teams/:teamId/settings` (demos_path, timezone)

### Demos/ingestao
- `GET /v1/teams/:teamId/demos/detected?status=detected`
- `POST /v1/teams/:teamId/demos/scan` (scan manual da pasta)
- `POST /v1/teams/:teamId/demos/:sourceId/ingest` (enfileira job)
- `GET /v1/teams/:teamId/jobs?type=ingest_demo`

### Stats/dashboard
- `GET /v1/teams/:teamId/stats/players?from&to&map&kind&side&player`
- `GET /v1/teams/:teamId/stats/team?from&to&map&kind`
- `GET /v1/teams/:teamId/stats/maps?from&to&kind`

### Sessoes/calendario
- `GET /v1/teams/:teamId/sessions?from&to&kind`
- `POST /v1/teams/:teamId/sessions`
- `PATCH /v1/teams/:teamId/sessions/:sessionId`
- `POST /v1/teams/:teamId/integrations/google/connect` (OAuth callback flow)
- `POST /v1/teams/:teamId/integrations/google/sync`

## 6) Fluxos chave do MVP

### Fluxo A: Novas demos ao logar
1. Front chama `GET /demos/detected`.
2. Se vazio, backend roda scan rapido em `demos_path`.
3. UI mostra lista de novas demos detectadas.
4. Usuario confirma ingestao (1 ou varias).
5. Jobs sao criados e processados no worker.
6. Dashboard atualiza quando job conclui.

### Fluxo B: Sessao com VOD
1. Coach cria sessao (`practice` ou `official`).
2. Informa horario, adversario/evento e `youtube_url`.
3. Sessao vira ponto central para agenda + analise.
4. Matches ingeridas podem ser vinculadas a `session_id`.

### Fluxo C: Google Calendar
1. Conectar conta Google por OAuth.
2. Sync cria/atualiza eventos no Google.
3. Alteracao relevante no app dispara sync (ou job manual).

## 7) Segurança minima obrigatoria (MVP)

- Hash de senha com `bcrypt` (custo adequado).
- Tokens OAuth criptografados em repouso.
- Controle de acesso por `team_id` + `role`.
- Logs de auditoria basicos: login, ingestao, alteracao de sessao, sync.
- Backup diario do `stats.db` + validacao de restore.
- Rate limit em endpoints de auth.

## 8) Plano de execucao em sprints

### Sprint 0 (2-3 dias) - Fundacao de produto
- Estruturar `cmd/api` e `cmd/worker`.
- Separar parser atual para `internal/ingest`.
- Criar framework de migracoes SQL.
- Criar tabelas de auth/acesso/config/jobs/sessions.

Entrega:
- API sobe, migra banco e responde healthcheck.

### Sprint 1 (4-5 dias) - Ingestao produto
- Implementar scan de pasta e tabela `demo_sources`.
- Enfileirar e processar jobs `ingest_demo`.
- Integrar pipeline atual sem quebrar deduplicacao por hash.
- Expor endpoints de deteccao e status.

Entrega:
- Usuario consegue detectar e ingerir demos pelo app.

### Sprint 2 (4-5 dias) - Dashboard MVP
- Endpoints agregados de players/team/maps.
- Filtros por periodo, mapa, tipo de sessao e lado.
- Tela web de dashboard com tabela e comparativos basicos.

Entrega:
- Coach consegue consultar performance diaria sem SQL.

### Sprint 3 (4-5 dias) - Sessoes + Google Calendar
- CRUD de sessoes com `youtube_url`.
- Integracao OAuth Google e sync inicial.
- Vinculo leve sessao <-> ingestao (manual no MVP).

Entrega:
- Agenda operacional centralizada no produto.

### Sprint 4 (2-3 dias) - Hardening
- Auditoria basica, backup/restore, tratamento de erro.
- Ajustes de UX no fluxo de demos novas.
- Documentacao de operacao e release da V1 beta.

Entrega:
- MVP pronto para uso controlado com 1-3 times piloto.

## 9) Riscos e mitigacoes

- API externa instavel (pracc/torneios/scout): manter fora do MVP.
- Dado sensivel (staff e docs): adiar para fase com seguranca reforcada.
- Crescimento de volume: manter jobs idempotentes e indices no SQLite.
- Aderencia de usuario: priorizar fluxo "login -> novas demos -> insights" com poucos cliques.

## 10) Criterios de pronto da Fase 1

- Coach loga e encontra demos novas automaticamente.
- Ingestao ocorre sem duplicar demos por rename.
- Dashboard responde perguntas diarias sem SQL manual.
- Sessao de treino/campeonato existe com link de VOD.
- Agenda sincroniza com Google Calendar ao menos em fluxo principal.

## 11) Ordem recomendada para iniciar agora

1. Refatorar `main.go` para extrair modulo `internal/ingest` (sem alterar logica atual).
2. Criar migracoes e tabelas de produto.
3. Subir API minima com `auth/me`, `teams/settings`, `demos/scan`.
4. Subir worker com `ingest_demo`.
5. Construir primeira tela web: "Novas demos detectadas".
