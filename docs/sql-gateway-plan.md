# Curral SQL Gateway — plano de desenvolvimento

**A [M6](sql-gateway-m6.md) mantém HTTP e rotação por ocupação como padrão.** A [M5](sql-gateway-m5.md) tem validação local e aceite multinó pendente. Consulte também os resultados da [M1](sql-gateway-m1.md), [M2](sql-gateway-m2.md), [M3](sql-gateway-m3.md) e [M4](sql-gateway-m4.md), além do [contrato HTTP](sql-gateway-contract.md).

A [M7](sql-gateway-m7.md) oferece um piloto opcional para contagens e somas inteiras no pool de lote. A [M8](sql-gateway-m8.md) mantém SQL geral em um worker e registra quando reavaliar a execução distribuída. As [entregas após o MVP](sql-gateway-roadmap.md) detalham os critérios de avanço.

**Objetivo** — atender mais consultas independentes em paralelo e preservar o tempo de resposta das consultas interativas sob carga pesada. Cada consulta roda por inteiro em um worker. O paralelismo dentro da consulta continua a cargo do DuckDB. Acelerar uma única consulta usando recursos de vários nós exigiria uma etapa futura de execução distribuída.

**Escopo inicial** — HTTP, um gateway, workers homogêneos de leitura, mesmo catálogo e mesmas regras. Usar dados sintéticos locais e validar Iceberg/R2 separadamente. Preservar `curral serve`. Os comandos `curral gateway` e `curral worker` são experimentais e têm um [guia de operação](sql-gateway.md). Escrita distribuída e divisão de um plano SQL entre nós ficam fora deste ciclo.

O [roteiro de fechamento do gateway HTTP](sql-gateway-roadmap.md#o-que-falta-para-fechar-o-gateway-http)
separa a homologação de escala e recuperação dos experimentos opcionais.

## Escala dos workers

O [plano M9 a M12](sql-gateway-roadmap.md#autoscaling-exclusivo-no-kubernetes)
tem [resultados locais](sql-gateway-kubernetes.md) e dois guias de operação.
O [operador Kubernetes](../deploy/kubernetes/README.md) controla a quantidade de
Pods em cada pool. A infraestrutura do cluster fornece nós quando necessário.
O gateway continua responsável por admissão, escolha do worker e confirmação
de drenagem. Os ensaios em um único servidor servem para regressão. O aceite
de capacidade exige máquinas independentes. Em Docker e servidores avulsos, a
[inclusão e retirada são manuais](../deploy/cluster/MANUAL.md).

## Ordem de execução

Cada linha é uma entrega integrada. As colunas de implementação avançam em paralelo. Cada tarefa tem um responsável pelo conjunto de arquivos indicado. O orquestrador controla as dependências e revisa o resultado antes de abrir a próxima entrega.

| Marco | gpt-6.3-astra | gpt-6.2-sol | Critério de saída |
| --- | --- | --- | --- |
| M1 · Base e contratos | A1 contrato HTTP e fronteiras de confiança em `docs/` · A2 seleção e reserva em `internal/gateway/` | S1 ambiente local de réplicas em `deploy/` · S2 gerador de carga em `tools/` | Medir a referência de um processo e a distribuição entre dois ou mais. Revisar contrato e provar que o seletor respeita capacidade sob concorrência. |
| M2 · MVP HTTP | A3 adaptar [runQuery](../internal/server/server.go) para o worker e limitar a leitura · A4 transporte autenticado e streaming | S3 CLI, configuração e registro estático · S4 integração de dois workers com clientes HTTP e Python | Uma URL faz consultas, dry run e descoberta de metadados. Validar paridade com o standalone de leitura e medir a interferência de cargas simultâneas no pool compartilhado. |
| M3 · Operação do cluster | A5 filas limitadas por classe, capacidade reservada e limites por identidade em um gateway · A6 cancelamento, falhas e drenagem | S5 inventário, sondagens e expiração · S6 métricas por classe e cenários de falha | Manter admissões interativas sob saturação do lote e garantir progresso dos lotes. Perder, reiniciar ou remover um nó não duplica consultas nem perde reservas. |
| M4 · Governança | A7 roteamento por Rego e isolamento de pools · A8 reconciliação de cotas e recarga coordenada | S7 configuração, validações e exemplos · S8 testes de isolamento, delegação e auditoria | Cumprir a meta de latência interativa com o pool de lotes saturado. Aplicar limites por usuário, ator e grupo entre pools. Impedir despacho com configuração divergente. |
| M5 · Escala e disponibilidade | A9 coordenação de cotas entre gateways · A10 sessões, tickets e cancelamento Flight SQL | S9 implantação e autoscaling · S10 carga, falhas e recuperação em múltiplos nós | Escalar de 1 a N e reduzir com drenagem. Dois gateways preservam cotas e cancelamento durante falhas. |
| M6 · Transporte e otimização | A11 protótipo gRPC/Arrow IPC · A12 afinidade de cache com limite de carga | S11 comparação HTTP × gRPC · S12 documentação de operação e reversão | Adotar a otimização apenas se os dados mostrarem melhoria sem regressão funcional, de isolamento ou de memória. |
| M7 · Trabalhos particionados | A13 plano SQL e proteções determinísticas · A14 redução exata, cancelamento e validação da fonte | S13 comparação de carga · S14 integração da CLI, políticas e auditoria | Validar igualdade, falhas parciais e isolamento. Condicionar a adoção a evidência de um limite de nó único. |
| M8 · Decisão de arquitetura | A15 autorização e recuperação · A16 consultas e resultados de referência | S15 rede e custos · S16 limites observados e lacunas | Comparar alternativas com a referência local e exigir evidência de um limite real antes de investir. |
| Capacidade por worker | A21 mapa de recursos e revisão · A22 seleção do worker sob a trava do escalonador | S19 carga e auditoria · S20 registro e rejeição de divergência na CLI | [Validar](sql-gateway-capacity.md) preferência simulada e ativa, pressão de vagas, compatibilidade e isolamento. |

### Dependências para o orquestrador

1. Abrir A1, A2, S1 e S2 juntas. S1 fornece um endpoint HTTP em loopback e uma base sintética reproduzível. S2 recebe URL, SQL, concorrência e número de requisições. A2 independe do transporte.
2. Após M1, congelar o contrato de requisição, erros, configuração e identidade. A3, A4, S3 e S4 trabalham contra esse contrato. O orquestrador integra o registro de comandos em `cmd/curral/main.go`, a documentação pública e o changelog.
3. Após M2, A5 usa a reserva de A2 e A6 usa os estados de S5. Publicar interfaces antes da implementação para S6 simular transições. Cotas nessa fase pertencem a um gateway. Não replicá-lo antes de A9.
4. Após M3, executar M4 e preparar em paralelo a infraestrutura de carga de S9/S10. Antes de ativar múltiplos gateways, validar a coordenação de A9 inclusive em partição. Em M5, manter afinidade ou estado compartilhado para tokens de sessão e cancelamento do [Flight](../internal/server/flight.go).
5. Usar o perfil de M5 para escolher os experimentos de M6. Manter HTTP como referência e caminho de retorno.

Usar até quatro frentes independentes por onda no Orca. Para arquivos comuns, definir um integrador ou isolar a mudança em worktree separada. Cada agente devolve arquivos, decisões, riscos, pendências e instruções de validação. O fim de uma tarefa libera a revisão. Só o orquestrador aprova a entrega.

## Contratos que precisam sobreviver à distribuição

- **Admissão.** O gateway autentica, preserva sujeito, emissor, ator e limites de delegação, escolhe um pool elegível e reserva um slot atomicamente. Minimizar `(em execução + reservado) / capacidade` sem contar o mesmo trabalho duas vezes. Desempatar sem concentrar tráfego. Não usar SQL ou cabeçalho do cliente para autorizar a escolha de um nó.
- **Execução.** O worker verifica a identidade do gateway por mTLS, a versão do protocolo e a revisão de configuração. Recusar identidade incompleta ou incompatível. Manter inspeção, decisão OPA, RLS, máscaras, reserva de auditoria e execução no mesmo fluxo de [Engine.Query](../internal/engine/engine.go). A política e o armazenamento devem impor leitura inclusive para administradores do pool. Não classificar segurança por prefixo SQL.
- **Cotas.** Reaproveitar [as regras de concorrência](../internal/server/concurrency.go). A admissão inicial conhece a identidade. Nos pools dedicados, o [controle de cotas](../internal/server/cluster_quota.go) mantém as reservas de admissão e exige confirmação do gateway para acrescentar um grupo ou restringir o limite após inspeção. Em pools compartilhados, recusar configurações de cotas que exigem reconciliação.
- **Transporte.** Preservar parâmetros, database, formato, limites, prazos, erros, trailers e cancelamento da [API](api.md). Propagar contrapressão com memória limitada. Depois de despachar, não repetir automaticamente a consulta. Uma falha após o início da resposta deve ser observável como interrupção. Liberar cada reserva uma única vez e isolar nós com execução incerta até reconciliação.
- **Dados.** Apenas snapshots imutáveis compartilhados em modo de leitura ou armazenamento remoto apropriado. Separar diretórios temporários e logs. Medir a defasagem de cache entre nós e definir a tolerância antes de habilitar cache de catálogo em produção.
- **Operação.** Distinguir processo vivo de nó pronto, com catálogo, capacidade, política e auditoria disponíveis. Correlacionar eventos por ID de requisição e worker. Manter segredos, credenciais e SQL bruto fora de métricas e relatórios.

## Validação de cada entrega

Durante as microetapas, escrever testes junto com o código e limitar a verificação a leitura de diff, formatação, configuração e compilação. **Não executar testes unitários por tarefa.** Ao integrar o marco, o orquestrador fixa a revisão avaliada e executa os controles abaixo, em paralelo quando independentes.

| Controle | Evidência exigida |
| --- | --- |
| Qualidade | Diff completo, arquivos novos incluídos, `git diff --check`, `gofmt -l .`, `go vet ./...`, `go vet -tags duckdb_arrow ./...` e build da CLI. |
| Regressão | Uma rodada integrada de `go test -race -count=1 -tags duckdb_arrow ./...` e `go test -count=1 ./internal/server ./internal/engine`. Incluir os novos pacotes afetados sem Arrow. Aplicar variantes de agente, cliente Python e fuzzers quando pertinentes, conforme [CI](../.github/workflows/ci.yml) e [CONTRIBUTING](../CONTRIBUTING.md). |
| Segurança | Revisão independente do diff, `go mod verify`, análise de dependências com `govulncheck` e cenários negativos aplicáveis ao marco. Avaliar exposição de portas, autenticação, permissões, identidade forjada, política divergente, leitura protegida, escrita recusada, logs e indisponibilidade de auditoria. |
| Integração | Repetir a carga sobre o artefato integrado. Verificar respostas conhecidas, distribuição e limites. A partir de M2 incluir cliente lento, cancelamento, falha antes e durante o streaming e retorno ao standalone. |

Registrar a revisão, ambiente, comandos, evidências, falhas, verificações não executadas e decisão de avançar ou bloquear. Agrupar correções e revalidar o conjunto afetado. Não liberar com falhas de isolamento, autorização, integridade de resposta, auditoria ou concorrência. Ao reverter, interromper novos despachos, drenar os workers e voltar ao endpoint anterior com a mesma política.

## Roteamento e isolamento de cargas

1. **M2 — medir a interferência.** O seletor usa ocupação relativa. Duas consultas ocupando um slot cada podem ter custos muito diferentes. Registrar a latência das consultas curtas quando há trabalho pesado em curso e quantas são recusadas por falta de capacidade.
2. **M3 — controlar a admissão.** Usar classes interativa e lote, inicialmente por mapeamento configurado de identidades autenticadas. Manter filas limitadas independentes com prazo. Reservar capacidade mínima para cada classe e dividir a capacidade restante de forma justa. Evitar que o primeiro lote da fila segure uma consulta curta com capacidade disponível. A reserva interativa fica protegida mesmo em períodos ociosos, pois um trabalho pesado iniciado pode durar minutos.
3. **M4 — isolar recursos.** Rego escolhe o pool autorizado a partir da identidade, do serviço e do contexto validado. Dentro dele, escolher um worker saudável com capacidade. Aplicar limites de CPU, memória e spill por processo ou nó. Um slot livre não assegura CPU ou memória livre. Não deslocar um lote para o pool interativo quando o primeiro saturar. Aplicar limites também a consultas caras vindas de clientes interativos.
4. **M5 — escalar por pool.** Considerar espera, taxa de recusas, ocupação e memória por classe. Medir também contenção no armazenamento, na rede e no próprio gateway. Aumentar réplicas do pool afetado e verificar o efeito no tempo de resposta.

## Experimento prioritário de carga mista

- Fixar o prazo interativo e a taxa de chegada antes de cada rodada. Enviar consultas curtas em cadência independente da conclusão da anterior, com concorrência limitada. Registrar chegadas atrasadas ou descartadas pelo gerador. Usar clientes separados para os lotes e confirmar pelas métricas que eles continuam executando durante a medição.
- Comparar tráfego interativo sozinho, tráfego misto no pool compartilhado e tráfego misto com reservas ou pools separados. Manter o mesmo orçamento total de CPU e memória ao avaliar isolamento. Em outra rodada, aumentar os recursos e medir a capacidade adicional. Incluir uma rajada de consultas curtas depois de os lotes ocuparem os slots.
- **Métrica principal** — consultas curtas válidas concluídas dentro do prazo divididas pelo total de consultas curtas programadas. Contar recusas, timeouts, respostas inválidas e descartes como metas perdidas. Separar perdas do gerador das do servidor. Publicar p95 e p99 de espera e duração por classe, consultas válidas/s, 429 e 503, progresso dos lotes e maior espera por admissão. Um cenário em que nenhum lote progride falha no critério de isolamento.
- A [matriz da M1](sql-gateway-m1.md) executa cada perfil em sequência com concorrência fixa. Usá-la para regressão. Definir o prazo e a meta percentual de carga mista após medir o perfil interativo isolado, antes de comparar estratégias.

### Riscos a validar antes de aumentar o número de nós

| Hipótese | Verificação |
| --- | --- |
| O roteamento melhora a vazão útil | Medir segundos de ocupação por classe, da reserva à liberação, além de requisições/s. Variar a proporção de lotes e simular uma consulta pesada originada por um dashboard. |
| Os pools isolam recursos | Repetir a carga com limites de CPU, memória e disco. Monitorar a banda de rede, o armazenamento compartilhado e o gateway. Incluir um cliente que consome uma exportação lentamente e separar tempo até o primeiro byte do tempo até o último. |
| O gateway escala independentemente dos dados | Cronometrar a leitura e verificação dos snapshots no boot do gateway e dos workers. Antes de adotar bases grandes, avaliar um manifesto autenticado com identificadores imutáveis. Manter no worker a verificação de que o conteúdo local corresponde ao manifesto. |
| Adicionar capacidade resolve picos | Medir tempo até o novo worker atender a primeira consulta e comparar com a duração das rajadas. Testar a perda de um nó, a inicialização com um nó ausente e a recuperação sem repetir consultas. Manter capacidade aquecida se o provisionamento chegar tarde. |
| Cada lote pode ser paralelizado com segurança | Comparar consultas independentes com partições do mesmo cálculo. Para particionar um trabalho, exigir snapshot comum, limites por trabalho, tratamento de falhas parciais e uma regra de combinação correta. Contagens distintas e médias globais exigem cuidado especial. |

## Experimento de escala

Comparar standalone, Caddy com réplicas e gateway nativo sob a mesma carga. Para 1, 2, 4 e 8 processos, registrar CPU, memória, threads, slots, versão, dados, custo de armazenamento quando disponível e concorrência do cliente. Separar cache frio e quente, consultas curtas, agregações e respostas grandes. Fazer aquecimento e pelo menos três repetições por cenário. Medir consultas válidas/s, p50/p95/p99, fila, memória, bytes, distribuição, 429, 503 e respostas incompletas. Referência de métricas em [operações](operations.md).

Comparar a vazão no mesmo orçamento de latência e erros. Registrar separadamente testes no mesmo host e testes em máquinas independentes. Definir o alvo numérico a partir de M1. Uma simulação local comprova distribuição, mas não dimensiona o ganho em produção.
