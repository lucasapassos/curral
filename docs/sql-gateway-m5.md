# M5 do SQL Gateway — validação local

**Decisão em 26/12/2026 — manter o uso experimental.** O ensaio local comprovou expansão e drenagem por pool, controle de cotas entre dois gateways e recuperação de novas consultas após perder um processo. Falta medir máquinas independentes e custos reais. Cada consulta continua inteira em um worker.

## Carga e capacidade

O [gerador de carga](../deploy/scale/HORIZONTAL.md) programou chegadas independentes por classe, com até 32 requisições simultâneas por classe e limite de 8 s no cliente. A meta deste ensaio exigiu pelo menos 99% das buscas com resposta correta em 250 ms e 95% dos lotes em 3 s, em **cada** repetição. O relógio começa na chegada programada. Recusas, erros e atrasos contam contra a meta. Os critérios da [M4](sql-gateway-m4.md) pertencem a outro perfil.

Um único gateway HTTP local, sem fila e sem coordenador, usou dois pools dedicados. A carga combinou buscas curtas de resultado conhecido e agregações sobre 100 milhões de pares da tabela sintética. A cada expansão entraram dois processos, um por classe. Cada worker recebeu um slot, uma thread DuckDB, 128 MiB gerenciados e 1 GiB de spill. Cada cgroup v2 limitou o processo a uma CPU, 768 MiB e zero swap. O orçamento total aumentou com o número de réplicas. Cliente, gateway e workers dividiram oito núcleos de um Intel Core Ultra 7 268V.

Para comparar diferentes limites de CPU, memória e temporários por nó,
consulte o [ensaio posterior em contêineres isolados](sql-gateway-isolated.md).

### Resultados sem regressão em paralelo

Cada linha mostra a maior combinação de chegadas que cumpriu as duas metas nas três repetições. As janelas de chegada duraram quatro segundos. A vazão é a mediana das respostas válidas por segundo até a conclusão da última requisição. Os percentis são os maiores de cada conjunto de três janelas.

| Workers por pool | Total de workers | Buscas/s oferecidas | Lotes/s oferecidos | Válidas/s | p95 e p99 das buscas (ms) | p95 e p99 dos lotes (ms) |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 2 | 40 | 5 | 44,99 | 7,99 / 9,00 | 177,63 / 185,72 |
| 2 | 4 | 60 | 8 | 67,18 | 7,28 / 7,80 | 187,88 / 190,46 |
| 3 | 6 | 90 | 14 | 101,39 | 7,38 / 8,02 | 189,89 / 191,49 |

**Sob a mesma carga de 90 buscas/s e 14 lotes/s**, as três configurações atenderam 1.080/1.080 buscas cada. Os lotes concluídos no prazo foram 57/168, 114/168 e 168/168, respectivamente. O último degrau foi o maior testado. A latência dos lotes bem-sucedidos ficou próxima entre as três configurações. O ganho veio da capacidade de executar mais lotes simultaneamente.

Nas [45 janelas medidas](sql-gateway-m5-results.csv), as 7.740 buscas cumpriram o prazo. Dos 1.116 lotes, 903 terminaram no prazo e 213 receberam 503. Não houve 429 nem resultados incorretos. O pico das médias de CPU do gateway por janela foi de aproximadamente 0,10 núcleo. As recusas se concentraram no pool de lotes. Este ensaio curto com dados locais e loopback não identifica limites de rede ou catálogo remoto. O CSV inclui CPU em segundos e a soma da memória residente por classe no fim de cada janela, que pode contar páginas compartilhadas mais de uma vez.

O registro dos 18 processos de worker levou de 1,632 a 1,956 s, com mediana de 1,746 s. A primeira consulta após cada mudança de tamanho levou, na mediana, 4,90 ms para a busca e 163,81 ms para o lote. São medições por classe em nove etapas, sem garantia de que o worker recém-adicionado recebeu a primeira consulta. O SHA-256 do snapshot foi `a98e9e6b6e899255f5507007efa2724521a8e345ee4deed3fdb213e89a23ce67`.

### Efeito de outras tarefas no host

Na primeira matriz, parte das janelas coincidiu com a regressão e o maior degrau aprovado nas três repetições foi de 20 buscas/s e 3 lotes/s com um worker por classe. Com dois ou três por classe, chegou a 40 buscas/s e 5 lotes/s. A 60 buscas/s e 8 lotes/s, três workers por classe concluíram 720/720 buscas e 94/96 lotes no prazo. As duas recusas ocorreram na mesma janela de 32 lotes, que ficou abaixo de 95%. Uma média agregada esconderia essa falha. O ensaio motiva reservar CPU para o gateway e observar as metas por janela em vez de dimensionar pela média global.

### Como repetir

Executar a partir da raiz em Linux com systemd de usuário e os [pré-requisitos do controlador](../deploy/scale/AUTOSCALE.md). Usar um destino livre para o binário.

```sh
mkdir -p bin
go build -tags duckdb_arrow -o bin/curral ./cmd/curral
python3 -B deploy/scale/autoscale_demo.py --curral-bin bin/curral
python3 -B deploy/scale/horizontal.py local --curral-bin bin/curral --phase faults
python3 -B deploy/scale/horizontal.py local --curral-bin bin/curral --phase load \
  --replicas 1,2,3 --repetitions 3 --seconds 4 --batch-rows 1000 \
  --step 5,1 --step 20,3 --step 40,5 --step 60,8 --step 90,14 > horizontal.jsonl
```

## Expansão e falhas

- **S9, autoscaling.** A demonstração usou amostras a cada 250 ms, quatro altas para crescer, oito baixas para reduzir e intervalo de estabilização zero. Com um cliente lento, a consulta enfileirada terminou com HTTP 200. A segunda instância de lote ficou pronta em 1,017 s após seu lançamento e 1,953 s após a chegada na fila, dentro da rajada de 5 s. As gerações 2, 3 e 4 comprovaram crescimento e redução com um stream aberto. Para rajadas menores que o tempo de detecção e partida, reservar capacidade com `warm`. Os parâmetros normais do controlador são mais conservadores.
- **S10, perda de processo.** Após SIGKILL no worker que transmitia NDJSON, a resposta parcial foi interrompida em 1,386 s. Uma nova consulta concluiu no sobrevivente em 1,447 s desde a queda e outra no substituto em 2,042 s. A auditoria confirmou um único despacho do SQL interrompido. A reserva incerta continuou ocupada. O substituto tinha outro ID autorizado.
- **S10, redução.** Ao retirar o substituto durante outro stream, o gateway parou de lhe atribuir trabalho em 2,017 s. O sobrevivente respondeu à nova consulta em 5,39 ms. As 100.000 linhas originais chegaram completas e a reserva chegou a zero em 2,079 s desde a publicação do inventário. A variação do tempo de admissão depende também do ciclo de sondagem de 2 s.
- **A9, dois gateways.** O [ensaio da CLI](../cmd/curral/cluster_m5_test.go) ocupou uma cota no primeiro e verificou a recusa 429 no segundo, inclusive para um grupo definido após inspeção. Após encerrar o primeiro gateway, o segundo continuou atendendo. Na perda do coordenador e após sua reinicialização, os gateways com a geração anterior recusaram novas admissões com 503. As [provas do protocolo](../internal/server/cluster_quota_coordinator_test.go) incluem partição, cancelamento e conclusão incerta.
- **A10, Flight SQL.** Dois listeners standalone rejeitam tokens de sessão e identificadores emitidos pelo outro. O cancelamento exige a mesma identidade e o identificador exato no processo de origem. Manter [afinidade por sessão](sql-gateway-flight.md) e preparar novamente após atualização ou reinício. Flight não participa das cotas HTTP.

O [coordenador](sql-gateway.md#coordinate-dedicated-pools-across-gateways) mantém estado em memória. A perda definitiva da resposta de aquisição ou liberação pode deixar cotas retidas até uma reinicialização coordenada. Filas e reservas de slots permanecem por gateway. O controlador local exige um único gateway. Os dois ensaios são independentes.

Também exercitamos os modos `prepare` e `external` do gerador contra dois endpoints HTTPS em loopback. O cliente Python recusou um certificado temporário sem identificador da autoridade emissora. Após emitir um certificado de teste com os identificadores corretos, mantendo a validação TLS, ambos os gateways atenderam a carga de verificação. Os dois retornaram 503 em `/readyz` com o coordenador parado e voltaram a atender após a troca coordenada de geração de todos os processos.

## Preparação de dados

O [manifesto Ed25519](sql-gateway.md#authenticate-snapshot-metadata) autenticou o mesmo resumo ao assinar e verificar. A tabela mostra medianas de três processos de CLI por operação, incluindo inicialização, em armazenamento temporário em memória. Para ampliar o snapshot de 100 mil linhas, acrescentamos `CREATE TABLE bulk AS SELECT hash(i) AS h FROM range(16777216) t(i)` antes de torná-lo imutável.

| Snapshot lido ao assinar | Assinatura com verificação integral | Verificação isolada do manifesto de 385 bytes |
| ---: | ---: | ---: |
| 536.576 bytes | 12,83 ms | 10,44 ms |
| 143.667.200 bytes | 89,44 ms | 10,82 ms |

A CLI verificou o manifesto sem o arquivo de dados presente e rejeitou assinatura alterada e catálogo divergente. Essa operação isolada não prova a atualidade dos dados nem a presença dos arquivos. Gateway e workers continuam lendo todo o snapshot na partida. Cada nova réplica da matriz exigiu uma leitura de 536.576 bytes para conferir o digest.

### Piloto Iceberg local

O [piloto separado](../deploy/scale/README.md#local-iceberg-read-pilot) usou PyIceberg, Arrow e DuckDB, com um serviço local que simulou respostas de catálogo e armazenamento de objetos. Os tempos do cache foram simulados. O segundo snapshot foi publicado após a leitura inicial. Cada linha representa uma consulta com soma conferida.

| Instante | Snapshot Iceberg | Soma | GET catálogo | GET objetos | Bytes recebidos | Tempo |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| 0 s | `4093518306781727770` | 49.995.000 | 1 | 3 | 36.859 | 18,49 ms |
| 4 s | `4093518306781727770` | 49.995.000 | 0 | 3 | 34.946 | 9,00 ms |
| 5 s | `742204211909035323` | 99.990.000 | 1 | 5 | 70.935 | 15,25 ms |

O leitor recusou credencial inválida e objeto fora da lista, projetou apenas a coluna permitida e entregou o resultado ao DuckDB com acesso externo desativado. Os objetos podem conter outras colunas. Antes de usar R2, validar credenciais de leitura restritas, destinos permitidos, política sobre tabelas e colunas, filtros, máscaras, auditoria e limites de transferência. Nenhum catálogo remoto foi habilitado no gateway.

## Qualidade e segurança

Base `880b504e6569` com as alterações locais M1–M5. Linux amd64, Go 1.27.5 e DuckDB 2.0.1. SHA-256 do binário Arrow medido `241126e98ea662cf52452334b13772449ee1ddccd2999949e6025da2df2b7f84`. O SHA-256 da lista ordenada de hashes dos 86 arquivos novos ou modificados com extensões Go, mod, rego, py, yaml e txt é `21cd009c19307e0a405d11229451c7231e83adad5d5237c5bff974d0de159ede`.

- A regressão `go test -race -count=1 -tags duckdb_arrow ./...` passou em 17 pacotes com testes, com cliente Python, carga mista e extensão local de spill habilitados. Passaram também os pacotes afetados sem Arrow e a regressão do agente com detector de corridas.
- A revisão independente identificou retenção evitável de cotas no cancelamento público durante a aquisição e durante o encerramento do gateway. A chamada privada agora termina sob seu próprio prazo e a liberação confirmada ocorre dentro da tarefa acompanhada, fora do bloqueio de atualização do inventário. Repetimos os testes de cluster, coordenador, pools, workers, gateway e Flight com detector de corridas e a regressão afetada sem Arrow.
- A revisão também identificou bloqueio da expansão durante uma drenagem incerta. O controlador passou a medir ocupação dos workers elegíveis e contar os que estão drenando no limite máximo. Os 22 testes Python passaram após corrigir o PID usado pelo dublê de processo no teste de drenagem.
- Passaram os builds padrão, Arrow e Arrow com agente, `go vet` nas quatro combinações de tags e `go mod verify`. O `govulncheck -tags duckdb_arrow ./...` não apontou vulnerabilidades conhecidas.

## Próximo critério de aceite

Repetir a [matriz em hosts independentes](../deploy/scale/HORIZONTAL.md#multi-host-load-driver) com janelas mais longas e gerador separado. Medir saturação de CPU e memória por processo, banda de rede, armazenamento e tempo no catálogo. Comparar o coordenador ligado e desligado e repetir as falhas de processo como falhas de nó e de rede. Usar esses resultados para priorizar a [M6](sql-gateway-roadmap.md).

Sem tarifas fornecidas, o custo por mil válidas permanece indeterminado. O gerador aceita `--gateway-hourly` e `--worker-hourly` e calcula `1000 × (preço/h do gateway + número de workers × preço/h por worker) × segundos observados / (3600 × respostas válidas)`. Orçar separadamente coordenador, catálogo, requisições, armazenamento e transferência. O piloto local não acessou R2.
