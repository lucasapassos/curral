# Validação da M3 do SQL Gateway

**Decisão em 26/12/2026 — M3 aprovada para uso experimental.** A reserva de um slot interativo manteve as buscas dentro do prazo nos ensaios locais de CPU e de disco. Com dois slots no total, essa escolha fez os lotes rodarem em sequência. A política é opcional e deve ser dimensionada conforme o prazo de cada classe.

**Objetivo** — atender buscas interativas enquanto dois lotes competem por dois slots e medir o custo da espera adicional. O critério local é concluir 60 buscas em até 100 ms cada, contando a espera desde a chegada programada, e concluir todos os lotes.

## Implementação

| Frente | Entrega |
| --- | --- |
| A5 | [Escalonador](../internal/gateway/scheduler.go) com reservas por classe, alternância de identidades, limites de espera e de execução por identidade e proteção contra liberação duplicada. |
| A6 | [Registro e drenagem](../internal/server/cluster_pool_membership.go) por geração de inventário e instância. [Reconciliação de cancelamentos](../internal/server/cluster_pool_cancel.go) com confirmação pelo worker original. |
| S5 | [Configuração](../cmd/curral/cluster_config.go) da admissão e do inventário local, com listener de métricas separado. |
| S6 | [Integração real da CLI](../cmd/curral/cluster_mixed_test.go), [troca de instâncias](../cmd/curral/cluster_mixed_inventory_test.go) e [gerador de carga mista](../deploy/scale/mixed_gateway.py). |

O gateway classifica as requisições pela identidade autenticada. Para chaves com delegação, a classe e os limites pertencem à chave. O worker continua avaliando as permissões do sujeito efetivo. Sem opções de admissão, o pool continua a recusar o excesso imediatamente. O [guia de operação](sql-gateway.md) detalha as opções de configuração, as métricas e o procedimento de drenagem.

## Ensaio de CPU

O ensaio usou a máquina da [M2](sql-gateway-m2.md), dois workers locais com uma thread e um slot cada, o mesmo snapshot de 100 mil linhas e auditoria nos três processos. Cada execução aqueceu o pool com dez leituras. O cliente programou 20 buscas com intervalo de 50 ms a partir de 180 ms depois da chegada dos lotes. A ordem dos três cenários foi alternada ao longo de três repetições. O cliente verificou os resultados escalares e reconciliou os identificadores e hashes com a auditoria e os contadores de requisições.

```sh
mkdir -p bin
go build -tags duckdb_arrow -o bin/curral ./cmd/curral
python3 -B deploy/scale/mixed_gateway.py --curral-bin bin/curral --batch-rows 12000 > bin/mixed.jsonl
```

Na primeira execução, com o parâmetro original de 6.000 linhas da segunda tabela, os lotes compartilhados terminaram antes das últimas buscas. Seis das 60 buscas passaram no pool compartilhado e todas passaram com reserva. Para sustentar a saturação durante a janela inteira, repetimos os três cenários com 12.000 linhas. Nos dois cenários com lote, as duas agregações terminaram após a última busca em cada repetição.

| Cenário | Buscas em até 100 ms | Recusas 503 | p95 das buscas | p99 das buscas | Lotes concluídos | Tempo para concluir o par |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Apenas buscas | 60/60 | 0 | 8,14 ms | 9,15 ms | — | — |
| Dois lotes sem reservas nem fila | 0/60 | 60 | — | — | 6/6 | 2,06 s |
| Um slot por classe e fila | 60/60 | 0 | 7,52 ms | 8,35 ms | 6/6 | 3,95 s |

Os percentis são as medianas dos percentis de cada repetição, somente para buscas concluídas, até o último byte. O tempo do par é a mediana do tempo de conclusão do último lote. Com reserva, a busca mais lenta levou 9,14 ms. O segundo lote esperou 1,99 s na mediana. O tempo para concluir o par cresceu cerca de 92%. A comparação quantifica o custo de serializar os lotes para proteger as buscas. Diferenças pequenas entre a execução isolada e a reservada não demonstram aceleração.

## Pressão de memória e disco

O primeiro ensaio de ordenação foi recusado pelo DuckDB. A configuração padrão da versão usada não tinha suporte à escrita de temporários criptografados. Para manter essa proteção, acrescentamos suporte opcional ao `httpfs` local, com o mesmo digest aprovado em todos os nós. O worker carrega uma cópia verificada durante a inicialização, sem instalar extensões pela rede. Consulte o [guia de operação](sql-gateway.md#enable-encrypted-spill-for-larger-reads).

Repetimos os três modos com a [ordenação determinística](../deploy/scale/README.md), 12,8 milhões de chaves por lote, 64 MiB de memória configurada no DuckDB e limite de 1 GiB de temporários por worker. Usamos `TMPDIR=/var/tmp` em disco local. A suíte de regressão ainda estava em execução neste host. O cliente confirmou as somas e o término dos lotes após a última busca. Os tamanhos são picos observados na soma dos arquivos, amostrados aproximadamente a cada 50 ms, e podem subestimar o pico real.

| Cenário | Buscas em até 100 ms | Lotes concluídos | Tempo para concluir o par | Pico de temporários nas três rodadas |
| --- | ---: | ---: | ---: | ---: |
| Apenas buscas | 60/60 | — | — | 0 MiB |
| Dois lotes sem reservas nem fila | 0/60 | 6/6 | 1,57 s | 202,3 a 208,4 MiB |
| Um slot por classe e fila | 60/60 | 6/6 | 2,76 s | 104,3 a 110,4 MiB |

Com reserva, a mediana da espera do segundo lote foi 1,37 s e a busca mais lenta levou 12,26 ms. A redução do pico agregado acompanha a execução de apenas uma ordenação por vez.

## Repetição com o binário final

Repetimos os dois ensaios após a regressão, com os mesmos parâmetros e três rodadas por cenário. As duas referências isoladas atenderam 60 de 60 buscas no prazo. Todos os pares de lotes terminaram. Os tempos dos pares na tabela são medianas.

| Carga | Buscas em até 100 ms sem reserva | Buscas em até 100 ms com reserva | Busca mais lenta com reserva | Par sem reserva | Par com reserva |
| --- | ---: | ---: | ---: | ---: | ---: |
| CPU | 0/60 | 60/60 | 6,88 ms | 1,98 s | 3,86 s |
| Disco | 5/60 | 60/60 | 7,38 ms | 1,15 s | 2,08 s |

Sem reserva, houve 60 recusas HTTP 503 no ensaio de CPU e 55 no de disco. No segundo caso, um dos lotes terminou antes da última busca em cada rodada. As cinco buscas atendidas chegaram depois que o primeiro slot ficou livre. A duração da saturação influencia diretamente o número de recusas.

## Verificações

- O orquestrador executou a suíte completa com detector de corridas, Arrow, cliente Python e carga mista habilitados. Os 17 pacotes com testes passaram. A regressão do agente e a execução dos pacotes afetados sem Arrow também passaram.
- Os testes de integração cobrem limites por chave delegada, cancelamento em fila, espera expirada, recusas por classe e identidade, leitores lentos e retomada do lote. O teste de inventário cobre a adição de um nó, drenagem com transferência aberta, substituição após confirmação, recusa de uma geração antiga e pool vazio.
- A primeira comparação de CPU precedeu a opção de disco. O ensaio de disco usou a nova opção. As últimas mudanças na CLI reforçaram a abertura de arquivos locais para evitar bloqueio se um arquivo especial substituir um arquivo regular.
- Após os ajustes, o orquestrador revalidou os pacotes afetados com e sem Arrow, incluindo o teste com temporários criptografados. Passaram os builds padrão, com Arrow e com Arrow e agente, o `go vet` nas quatro combinações de tags e o `go mod verify`. O `govulncheck -tags duckdb_arrow ./...` não encontrou vulnerabilidades conhecidas.
- Para identificar a versão local sobre a base `880b504e6569`, o SHA-256 da lista ordenada de hashes e caminhos dos 54 arquivos alterados ou novos de código e configuração foi `8de9a2357c09cb3ae3b8c1170966a8f4130877339e501527f94e15a36ba855db`. A lista inclui as extensões `.go`, `.py`, `.mod`, `.yaml`, `.rego` e `.yml`.

## Limites

- O inventário local é mantido por um operador ou controlador externo. O gateway verifica a identidade e a revisão dos workers. A M3 não provisiona máquinas nem coordena vários gateways.
- Havendo menos slots saudáveis do que a soma das reservas, a classe interativa tem prioridade. Sem capacidade remanescente, os lotes podem aguardar até o prazo. Monitorar `curral_gateway_degraded`.
- Uma confirmação de cancelamento perdida mantém a reserva até a confirmação pela mesma instância. Se ela for perdida definitivamente, a intervenção do operador continua necessária. Nunca repetir a consulta SQL para tentar recuperar a resposta.
- A divisão por slots não isola memória, CPU, disco ou largura de banda. A [M4](sql-gateway-roadmap.md#m4--governança-e-isolamento) deve aplicar limites de recursos por pool e reconciliar cotas definidas por política. A escala em hosts independentes permanece uma medição da M5.
