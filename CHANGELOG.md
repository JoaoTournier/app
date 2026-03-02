# Changelog

## 2026-02-22

### [Implementado] Deduplicação por hash (SHA-256) e ingestão incremental real
- Parser agora evita reprocessar demos já existentes usando `demo_hash`.
- Backfill automático de hash para partidas antigas do `stats.db`.
- Mesmo arquivo com nome diferente não entra duplicado.

Impacto:
- Mais rápido e confiável no dia a dia.

Status:
- `ok`

---

### [Implementado] Banco SQLite direto no Go
- Integração SQL direta no `main.go` com `modernc.org/sqlite`.
- Atualização de tabelas com `UPSERT`.
- Estrutura principal consolidada: `matches`, `players`, `teams`, `team_aliases`, `player_match_stats`, `player_match_side_stats`, `team_lineups`.

Impacto:
- Não depende de import manual para o banco.

Status:
- `ok`

---

### [Implementado] Geração automática de outputs consolidados
- `stats.csv`
- `team_lineups.csv`
- `stats.db`
- `queries_examples.sql`

Impacto:
- Um comando só atualiza tudo.

Status:
- `ok`

---

### [Implementado] Normalização de nomes de times (aliases)
- Suporte a variações de nome (ex.: patrocinador).
- Base inicial via `team_aliases.csv`.

Impacto:
- Evita fragmentação de estatísticas por naming inconsistente.

Status:
- `ok`

---

### [Implementado] Métricas principais por jogador (geral + CT/TR)
- `kills`, `deaths`, `assists`, `headshots`
- `kdr`, `kpr`, `dpr`
- `adr`, `kast`, `impact`
- `first_kills`, `first_deaths`, `opening_duel_win_pct`
- splits por lado (`_ct`, `_tr`)

Impacto:
- Base estatística consistente para análises e comparações.

Status:
- `ok`

---

### [Implementado] Documento de status do projeto
- Criado `PROJECT_STATUS.md` com visão geral, funcionalidades, limites, próximos passos e comandos úteis.

Impacto:
- Facilita onboarding e controle técnico.

Status:
- `ok`

---

## Template para próximas entradas

```md
## YYYY-MM-DD

### [Implementado|Ajustado|Pendente] Título curto
- item 1
- item 2

Impacto:
- resultado prático

Status:
- `ok|ajustado|pendente`
```
