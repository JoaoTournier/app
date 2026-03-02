# CS2 Analytics - Project Status

## 1) Objetivo do projeto
Construir um banco de dados de CS2 a partir de demos (`.dem`) para:
- automatizar coleta de estatísticas;
- alimentar análises (incluindo planilhas);
- permitir consultas rápidas sem reprocessar tudo toda hora.

Parser principal usado:
- `demoinfocs-golang` (Go).

---

## 2) Estado atual (implementado)

### 2.1 Pipeline principal
Comando único:

```bash
cd "/Users/joaotournier/Documents/New project"
GOCACHE=/tmp/gocache go run main.go "/Users/joaotournier/Documents/New project"
```

Esse comando:
1. varre arquivos `.dem` (arquivo ou pasta);
2. deduplica por **hash SHA-256** (não por nome de arquivo);
3. processa **apenas demos novas**;
4. atualiza `stats.db` (SQLite);
5. regenera saídas consolidadas:
- `stats.csv`
- `team_lineups.csv`
- `queries_examples.sql`

---

### 2.2 Incremental real (otimização)
Implementado:
- persistência de `demo_hash` na tabela `matches`;
- backfill automático de hash para partidas antigas no banco;
- skip automático de demos já processadas, mesmo se o arquivo for renomeado.

Resultado prático:
- economia grande de tempo;
- evita parse repetido.

---

### 2.3 Métricas atuais por jogador (geral)
- `kills`
- `deaths`
- `assists`
- `headshots`
- `kdr`
- `kpr`
- `dpr`
- `adr`
- `kast`
- `impact`
- `first_kills`
- `first_deaths`
- `opening_duel_win_pct`

Também por lado:
- CT: mesmas métricas (sufixo `_ct`)
- TR: mesmas métricas (sufixo `_tr`)

---

### 2.4 Dados de partida
Campos de contexto já coletados:
- arquivo da demo (`demo_file`);
- data da demo (`demo_date`);
- mapa (`map_name`);
- servidor (`server_name`);
- times do confronto (raw e normalizados);
- quem começou de CT/TR;
- score por lado (incluindo score por time e por side).

---

### 2.5 Normalização de nomes de time
Arquivo usado:
- `team_aliases.csv`

Função:
- mapear variações de naming para nome canônico.

Exemplos:
- `100 Thieves Roobet -> 100 Thieves`
- `100Thieves Roobet -> 100 Thieves`
- `9F Sharks -> Sharks`

---

### 2.6 Lineups
Arquivo:
- `team_lineups.csv`

Entrega:
- line por time canônico;
- ranking de lineups por frequência;
- quantidade de jogos por lineup;
- nomes e steam IDs;
- raw names observados nos campeonatos.

---

## 3) Banco de dados (`stats.db`)

### 3.1 Tabelas principais
- `matches`
- `players`
- `teams`
- `team_aliases`
- `player_match_stats`
- `player_match_side_stats`
- `team_lineups`

### 3.2 Chaves/consistência
- `matches.demo_file` único;
- `matches.demo_hash` com índice único parcial (quando presente);
- `player_match_stats` chave composta: `(match_id, steam_id64)`;
- `player_match_side_stats` chave composta: `(match_id, steam_id64, side)`.

---

## 4) Arquivos importantes do projeto
- `/Users/joaotournier/Documents/New project/main.go` -> parser + pipeline incremental + escrita CSV/SQLite.
- `/Users/joaotournier/Documents/New project/stats.db` -> banco consolidado.
- `/Users/joaotournier/Documents/New project/stats.csv` -> export completo.
- `/Users/joaotournier/Documents/New project/team_lineups.csv` -> lineups consolidadas.
- `/Users/joaotournier/Documents/New project/team_aliases.csv` -> aliases de time.
- `/Users/joaotournier/Documents/New project/queries_examples.sql` -> queries de referência.
- `/Users/joaotournier/Documents/New project/PROJECT_STATUS.md` -> este documento.

---

## 5) Consultas que já conseguimos responder
Exemplos:
- média de kills de um jogador por mapa (ex.: `dev1ce` em Dust2/Nuke);
- filtros por lado inicial (`started_side = 'CT'` ou `TR`);
- top KPR/KDR por amostra mínima;
- lineups por time e frequência;
- histórico consolidado multi-demo.

---

## 6) Limites atuais (conhecidos)
- Sem automação de agendamento (rodagem manual por comando).
- Sem API/web dashboard ainda (consulta via SQL/CSV).
- Métricas proprietárias HLTV (`Swing` oficial e `Rating 3.0`) não implementadas.

---

## 7) Próximos passos sugeridos
1. criar pacote de queries “prontas de análise” (com parâmetros simples);
2. criar exportações específicas para planilha (aba por tema);
3. adicionar mais contexto por round (econ, plant status, clutch markers);
4. criar CLI com comandos (`ingest`, `export`, `query`);
5. versionar snapshots mensais para auditoria de números.

---

## 8) Comandos úteis
Rodar pipeline:

```bash
cd "/Users/joaotournier/Documents/New project"
GOCACHE=/tmp/gocache go run main.go "/Users/joaotournier/Documents/New project"
```

Ver tabelas do banco:

```bash
cd "/Users/joaotournier/Documents/New project"
sqlite3 stats.db ".tables"
```

Executar queries de exemplo:

```bash
cd "/Users/joaotournier/Documents/New project"
sqlite3 stats.db < queries_examples.sql
```

---

## 9) Resumo executivo
O projeto já saiu de parser simples para um pipeline de dados robusto:
- multi-demo;
- incremental por hash;
- normalização de teams;
- banco SQLite consolidado;
- outputs prontos para análise.

Base sólida para evoluir para análises mais avançadas.
