# Validação da M4 do SQL Gateway

**Decisão em 26/12/2026 — M4 aprovada para uso experimental com um gateway.** Os pools dedicados cumpriram a meta interativa e mantiveram o progresso dos lotes com as cotas ativas. A comparação local não demonstrou ganho de vazão sobre a M3.

## Escopo e critérios

A M4 separa consultas interativas e lotes em processos DuckDB dedicados. Cada consulta permanece inteira em um worker. O objetivo é preservar a meta da [M3](sql-gateway-m3.md) sob o mesmo orçamento e aplicar a política mesmo quando uma identidade usa os dois pools. A meta local por perfil é atender 60 de 60 buscas em até 100 ms desde a chegada programada até o último byte e concluir os seis lotes.

| Frente | Entrega | Evidência |
| --- | --- | --- |
| A7 | [Escalonamento por pool](../internal/gateway/scheduler.go) e decisão Rego no gateway e no worker | [Rotação, fila, retirada e recuperação de capacidade](../internal/gateway/pools_test.go), [regras inválidas](../internal/policy/pool_test.go) |
| A8 | [Cotas compartilhadas](../internal/server/cluster_quota.go) entre pools e confirmação antes de executar | [Concorrência, cancelamento, decisão única e mTLS](../internal/server/cluster_quota_test.go) |
| S7 | [Vínculos de workers, orçamentos e configuração](../cmd/curral/cluster_pools.go) na mesma revisão | [Validação de flags e inventário](../cmd/curral/cluster_pools_test.go), [exemplo de política](../deploy/cluster/pools.rego) |
| S8 | [Carga, delegação, filtros, máscaras e auditoria](../cmd/curral/cluster_m4_test.go) | [Recusa de revisão divergente e nova instância compatível](../cmd/curral/cluster_m4_revision_test.go) |

As opções da M4 são explícitas. A configuração anterior continua usando o pool compartilhado. O [guia de operação](sql-gateway.md#dedicated-worker-pools) descreve as opções e o [contrato](sql-gateway-contract.md#private-quota-decision) detalha a confirmação de cotas. Uma regra de concorrência aplicada após a inspeção acrescenta uma ida e volta privada. A reserva inicial continua valendo mesmo se surgir outro grupo.

## Comparação reproduzível

Executar os [comandos da matriz](../deploy/scale/README.md#compare-dedicated-pools-and-reservations) na máquina da [M2](sql-gateway-m2.md). Os dois cenários usam um gateway, dois workers com um slot e uma thread cada, snapshot local de 100 mil linhas, autenticação por chave, mTLS e auditoria. Cada worker roda em um cgroup v2 próprio. O gerador lê do kernel a quota de uma CPU, o teto de 768 MiB de memória e a desativação do swap. O gateway e o cliente rodam no mesmo host, fora desses limites.

- Na M3, o gateway reserva um slot por classe no pool compartilhado. Na M4, o worker `a` atende às buscas e o `b` processa os lotes. A regra da M4 exige a confirmação de um grupo compartilhado com limite dois após a inspeção.
- Cada cenário começa com dez buscas de aquecimento. Em seguida chegam dois lotes e, após 180 ms, vinte buscas a intervalos de 50 ms. Repetimos três vezes, alternando a ordem. O cliente verifica resultados, classe, destino, identificadores, revisão, hashes e contadores de requisições.
- No perfil de CPU, cada lote agrega um produto cartesiano de 100 mil por 12 mil linhas, com 128 MiB de memória no DuckDB. No perfil de disco, cada lote ordena 12,8 milhões de chaves, com 64 MiB no DuckDB e spill criptografado em disco local sob `/var/tmp`. Ambos os perfis limitam temporários do DuckDB a 1 GiB por processo.

## Resultado final sem a regressão em paralelo

| Perfil | Modo | Buscas até 100 ms | p95 / p99 das buscas | Busca mais lenta | Lotes concluídos | Tempo do par | Consultas válidas/s |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| CPU | M3 reservas | 60/60 | 6,85 / 7,08 ms | 7,16 ms | 6/6 | 3,91 s | 5,63 |
| CPU | M4 dedicados | 60/60 | 7,10 / 7,39 ms | 7,62 ms | 6/6 | 3,92 s | 5,62 |
| Disco | M3 reservas | 60/60 | 6,90 / 7,28 ms | 10,49 ms | 6/6 | 2,85 s | 7,72 |
| Disco | M4 dedicados | 60/60 | 9,45 / 10,70 ms | 11,86 ms | 6/6 | 2,92 s | 7,53 |

| Perfil | Modo | Fila das buscas p95 / p99 | Fila dos lotes p95 / p99 | Maior espera de lote |
| --- | --- | ---: | ---: | ---: |
| CPU | M3 reservas | 0,010 / 0,010 ms | 1,948 s | 1,954 s |
| CPU | M4 dedicados | 0,009 / 0,011 ms | 1,979 s | 1,979 s |
| Disco | M3 reservas | 0,010 / 0,011 ms | 1,486 s | 1,499 s |
| Disco | M4 dedicados | 0,008 / 0,009 ms | 1,466 s | 1,867 s |

Usamos a mediana das três rodadas para os percentis, o tempo do par e a vazão. Cada rodada oferece 22 consultas e mede a vazão até o término do último lote. Essa taxa depende da janela de chegada e do tempo dos lotes. Com dois lotes por rodada, p95 e p99 coincidem com o máximo da rodada, tanto para a fila quanto para o tempo de conclusão do par. Não houve respostas 429 ou 503 na matriz. Os dois lotes terminaram após a última busca em todas as rodadas.

No ensaio de disco, os picos amostrados dos temporários ficaram entre 99,0 e 104,6 MiB na M4. O p95 interativo medido foi 2,55 ms maior que na M3. A amostra é pequena e combina a mudança de escalonamento e a confirmação de cotas. Não permite atribuir a diferença a uma causa específica.

No [ensaio do dashboard](../deploy/scale/check_pools.py), uma agregação interativa com limite de execução de 150 ms recebeu HTTP 504 após 158,50 ms de ponta a ponta. A consulta curta seguinte levou 4,83 ms enquanto o lote ainda estava ativo. Ambos os lotes terminaram. Após a recarga coordenada, os registros de auditoria confirmaram que a mesma busca passou do worker `a` ao `b` sob outra revisão.

## Interferência durante a regressão

Em uma primeira matriz, com outros testes em paralelo no host, ambos os modos cumpriram 60/60 buscas e 6/6 lotes por perfil. A busca mais lenta da M4 levou 13,08 ms no perfil de CPU e 43,28 ms no de disco. O pico de memória observado no cgroup do lote chegou a 219,7 MiB no perfil de disco, acima dos 64 MiB configurados no DuckDB. O cgroup contabiliza também memória fora do gerenciador do DuckDB, incluindo cache de arquivos. Dimensionar os dois limites separadamente.

## Verificações da entrega

- Base `880b504e6569` com as alterações locais da M1 à M4. Linux amd64, Go 1.27.5 e DuckDB 2.0.1. SHA-256 do executável Arrow medido `a0f5319a9db592833ccc78108094842b025107bcac0a332051a53b1e232a7506`. O resumo SHA-256 da lista de hashes dos 67 arquivos alterados ou novos de código e configuração é `43b2e7312b8a57e0fc6fd5f9a05fcc511a20f2d647493506b965daf3add8b982`, com os mesmos critérios da M3.
- A primeira regressão encontrou duas comparações de estruturas que deixaram de compilar com a inclusão do mapa de pools. As asserções agora comparam também o conteúdo do mapa. A rodada completa de `go test -race -count=1 -tags duckdb_arrow ./...` passou nos 17 pacotes com testes, com o cliente Python, carga mista e extensão local para spill habilitados. Também passaram os pacotes afetados sem Arrow e a regressão do agente com detector de corridas.
- O orquestrador verificou os builds padrão, Arrow e Arrow com agente, `go vet` nas quatro combinações de tags, `go mod verify` e `govulncheck -tags duckdb_arrow ./...`. A análise não identificou vulnerabilidades conhecidas. Os testes de integração verificaram a recusa de classes inválidas, o descarte de sugestões de roteamento do cliente, cotas entre atores e grupos, a preservação de filtros e máscaras, cancelamentos e a recusa de uma topologia divergente.
- A revisão independente apontou o prazo fixo de 30 segundos do supervisor. O prazo agora é configurável por processo com `--startup-timeout`. Para verificar a correção, um wrapper local atrasou 31 segundos antes de iniciar cada worker e o gateway. As duas gerações abriram com prazo de 35 segundos, a consulta seguiu a nova regra de roteamento e os processos antigos saíram. Esse ensaio simula o tempo de partida. O custo de verificar snapshots grandes ainda precisa de medição.

## Operação e limites

- O [supervisor local](../deploy/scale/run_pools.py) aguarda o encerramento do gateway e dos dois workers antes de abrir outra geração. Há interrupção do serviço. Se a nova configuração falhar, restaurar a versão anterior e reiniciar. A revisão inclui os vínculos de todos os IDs. O inventário pode ativar ou remover um ID já previsto.
- A classe é decidida pela política de identidade e operação. Um dashboard pode ocupar o próprio pool com trabalho pesado. Limites de execução e de concorrência reduzem esse risco. O roteamento por custo está previsto na M6.
- A indisponibilidade de todo um pool gera recusas 503 para essa classe. Reservar processos exclusivos pode deixar recursos ociosos. A memória e a CPU do processo dependem da configuração do sistema operacional. A banda de disco e de rede segue compartilhada.
- As cotas dependem de um único gateway e permanecem reservadas quando a conclusão é incerta. Uma instância perdida pode exigir intervenção. A [M5](sql-gateway-roadmap.md#m5--capacidade-adicional-dados-e-disponibilidade) precisa validar a coordenação entre gateways, falhas e a capacidade sustentável em máquinas independentes. Ainda não há provisionamento automático.
