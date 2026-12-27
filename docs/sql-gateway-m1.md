# Validação da M1 do SQL Gateway

**Decisão em 26/12/2026 — avançar para o MVP HTTP.** A referência local distribuiu a carga entre todas as réplicas e preservou as respostas verificadas. O acesso direto foi mais rápido nos três cenários desta execução. A fila média ficou abaixo de 4 µs em todos os casos. Com oito clientes e oito slots já no primeiro processo, a carga não gerou fila significativa para justificar mais capacidade. A próxima medição deve incluir saturação controlada e máquinas independentes antes de definir ganhos esperados em produção.

## Método

- Base `880b504e6569` com as alterações da M1 na árvore de trabalho. Linux amd64, Intel Core Ultra 7 268V, oito CPUs lógicas, aproximadamente 31 GiB de RAM. Go 1.27.5, DuckDB 2.0.1, Arrow habilitado e Caddy 2.11.7. Sem Docker.
- Executar [a matriz local](../deploy/scale/README.md#compare-all-configurations) com o [cliente de carga](../tools/scale/README.md). Os processos de cliente, proxy e banco compartilham o mesmo host. Cada réplica usa `curral serve`, uma thread DuckDB, oito slots, auditoria separada e uma cópia em memória das mesmas 100 mil linhas. O proxy usa `least_conn`. O seletor nativo foi exercitado nos testes Go e só será conectado à API na M2.
- Três repetições por cenário com oito requisições simultâneas. Por repetição, 1.000 agregações, 400 buscas e 40 respostas grandes, cada carga precedida por 10% de aquecimento. Medianas das três taxas e dos três percentis por cenário. Os contadores de distribuição e fila incluem aquecimento. RSS soma os processos Curral ao término de cada cenário, excluindo cliente e proxy.
- Foram 21.600 requisições medidas, 2.160 de aquecimento e 144.627.600 bytes de corpo nas respostas medidas. Zero falhas, inclusive 429 e 503. O cliente verificou o valor escalar nas duas consultas menores. Para a grande, validou o formato JSON, a contagem declarada e a integridade do transporte. Os contadores de sucesso dos servidores coincidiram com o total de requisições.
- São amostras curtas em ambiente compartilhado. A comparação avalia o caminho HTTP local com dados em memória. Latência de armazenamento, cache remoto, custo do R2 e desempenho multinó permanecem em aberto.

## Resultados

### Agregação

| Modo | Réplicas | Consultas/s | p50 (ms) | p95 (ms) | p99 (ms) | Fila média (µs) | RSS (MiB) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Direto | 1 | 1455,9 | 5,25 | 9,23 | 11,19 | 0,58 | 108 |
| Caddy | 1 | 1021,2 | 7,48 | 12,56 | 14,46 | 0,65 | 122 |
| Caddy | 2 | 1038,8 | 7,28 | 11,42 | 13,44 | 0,70 | 232 |
| Caddy | 4 | 1082,6 | 7,31 | 11,31 | 13,85 | 0,65 | 450 |
| Caddy | 8 | 857,5 | 8,50 | 14,00 | 20,03 | 0,98 | 865 |

### Busca por ID

| Modo | Réplicas | Consultas/s | p50 (ms) | p95 (ms) | p99 (ms) | Fila média (µs) | RSS (MiB) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Direto | 1 | 1388,5 | 5,30 | 10,03 | 11,30 | 0,38 | 110 |
| Caddy | 1 | 729,2 | 10,72 | 18,16 | 20,71 | 0,75 | 126 |
| Caddy | 2 | 1121,6 | 6,83 | 10,22 | 11,56 | 1,29 | 236 |
| Caddy | 4 | 853,1 | 9,21 | 16,22 | 19,80 | 0,76 | 454 |
| Caddy | 8 | 960,6 | 7,77 | 12,37 | 14,22 | 0,96 | 878 |

### Resposta com 10 mil linhas

| Modo | Réplicas | Consultas/s | p50 (ms) | p95 (ms) | p99 (ms) | Fila média (µs) | RSS (MiB) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Direto | 1 | 548,3 | 13,74 | 20,81 | 23,43 | 0,50 | 139 |
| Caddy | 1 | 186,1 | 38,14 | 60,11 | 63,03 | 1,13 | 151 |
| Caddy | 2 | 354,4 | 20,98 | 26,31 | 28,93 | 3,66 | 285 |
| Caddy | 4 | 200,2 | 37,87 | 43,67 | 46,39 | 1,37 | 523 |
| Caddy | 8 | 352,8 | 21,64 | 27,04 | 28,09 | 0,80 | 989 |

### Requisições por réplica

| Modo | Réplicas | Agregação | Busca | Resposta grande |
| --- | ---: | --- | --- | --- |
| Direto | 1 | 3300 | 1320 | 132 |
| Caddy | 1 | 3300 | 1320 | 132 |
| Caddy | 2 | 1689, 1611 | 671, 649 | 66, 66 |
| Caddy | 4 | 795, 869, 881, 755 | 261, 398, 405, 256 | 31, 35, 35, 31 |
| Caddy | 8 | 444, 405, 413, 408, 412, 419, 396, 403 | 166, 161, 170, 164, 170, 171, 159, 159 | 18, 17, 17, 15, 17, 15, 16, 17 |

## Controles de entrega

| Verificação | Evidência |
| --- | --- |
| Código e build | Revisão do diff e dos arquivos novos, formatação Go, sintaxe Python, links locais, `go vet` e compilação da CLI com e sem `duckdb_arrow` aprovados. |
| Regressão | `go test -race -count=1 -tags duckdb_arrow ./...` passou em 17 pacotes com testes. Sem Arrow passaram `internal/server`, `internal/engine`, `internal/gateway` e `tools/scale`. |
| Segurança | `go mod verify` aprovado. O primeiro `govulncheck` apontou 19 avisos na biblioteca padrão do Go 1.27.1. A versão mínima passou a 1.27.5 e `govulncheck -tags duckdb_arrow ./...` terminou sem achados. A análise cobre o código Go examinado. |
| Integração | Teste adicional com 40 leituras por modo, direto e via duas réplicas. Todas retornaram 4.950.000. Sem credencial houve 401 e DELETE recebeu 403 nos dois modos. Encerramento limpo e remoção dos temporários confirmados. |
| Escopo | O modo agente, o cliente Python de produção, o armazenamento externo e os fuzzers específicos do planner ficaram fora desta rodada. As alterações da M1 não modificam esses componentes. |

**Meta inicial de comparação da M2** — usar duas réplicas e repetir as mesmas consultas com Caddy e com o gateway no mesmo host e na mesma janela. Exigir zero respostas incorretas, nenhuma quebra de isolamento e distribuição entre os dois workers. Investigar variações acima de 10% na vazão ou no p95 em relação ao Caddy antes de atribuí-las ao transporte. Esse limiar é uma referência de engenharia para o experimento.
