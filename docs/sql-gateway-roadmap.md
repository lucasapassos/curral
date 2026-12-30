# Curral SQL Gateway — entregas após o MVP

**Status** — A [M8](sql-gateway-m8.md) recomenda manter SQL geral em um worker após medir quatro operações no ambiente local. A [M7](sql-gateway-m7.md) implementa o piloto local de agregações particionadas. A [M6](sql-gateway-m6.md) avaliou roteamento e transporte. O aceite de escala da [M5](sql-gateway-m5.md) em máquinas independentes continua pendente. O [plano de desenvolvimento](sql-gateway-plan.md) define as tarefas e os controles de cada entrega. O [guia de operação](sql-gateway.md) descreve o que já está implementado.

**Decisão de escopo.** O autoscaling de workers é exclusivo do
[Kubernetes](#autoscaling-exclusivo-no-kubernetes). O controlador local
permanece como ferramenta de teste. A capacidade de instalações avulsas
e do Docker Compose é [administrada manualmente](../deploy/cluster/MANUAL.md).

**Prioridade** — proteger consultas interativas enquanto os lotes continuam progredindo. Cada consulta em `/v1/query` continua tendo um único worker responsável. O processamento de um trabalho em várias máquinas tem critérios de entrada próprios.

O [ensaio com nós isolados](sql-gateway-isolated.md) complementa a M5 e a M8 com uma comparação entre ampliar um worker e acrescentar outro no mesmo host. O teste de limites registra a resposta de uma consulta sob restrições de memória e espaço temporário.

A [entrega de pools heterogêneos](sql-gateway-capacity.md) acrescenta
orçamentos por worker e duas opções de roteamento dentro da classe autorizada.
O [roteamento adaptativo](sql-gateway-adaptive.md) permite observar CPU,
memória e temporários do worker antes de desempatar a seleção.
O [autoscaling adaptativo local](sql-gateway-autoscaling.md) usa a telemetria
e o histórico de demanda para ampliar e reduzir cada pool.
O [ensaio de previsão de rajadas](sql-gateway-predictive.md) compara
reação à demanda, reserva fixa e aquecimento antecipado no mesmo host.
A [calibração automática](sql-gateway-calibration.md) mede as partidas por
pool, estima a regularidade das chegadas e limita as reservas por minuto.

## Validação de operação local

As [entregas M13 a M20](sql-gateway-lab.md) cobrem revisão, instalação,
troca de revisão, falhas e medições sintéticas. O [laboratório](../deploy/lab/README.md)
reproduz a jornada. As [entregas M21 a M27](sql-gateway-operations.md)
tratam as falhas observadas na recuperação de workers, na coordenação,
no roteamento entre gateways, na expansão dos pools e na gestão do deploy.
A [Onda 1, M28 e M29](sql-gateway-wave1.md) mede o efeito de falhas,
o isolamento de grupos no Kubernetes e o custo de dez configurações locais.
A [Onda 2, M30 e M31](sql-gateway-wave2.md) trata as reservas retidas
após a queda de um gateway e mede o custo de reagir a rajadas curtas.
A validação em máquinas independentes permanece como critério de aceite externo.

## O que falta para fechar o gateway HTTP

O objetivo deste ciclo é atender mais consultas independentes e proteger
a classe interativa. O escopo local cobre a execução de cada consulta em
um worker sobre um snapshot de leitura. O aceite em produção continua aberto.

| Pendência | Evidência necessária para fechar |
| --- | --- |
| Escala em máquinas independentes (M5) | Executar a [matriz multinó](../deploy/scale/HORIZONTAL.md#multi-host-load-driver) com gerador separado e repetir a mesma carga de 1 a N workers. Registrar a maior taxa sustentável por classe, recusas, CPU, memória, rede, catálogo e custo por mil consultas válidas. A [referência local](sql-gateway-m5.md) exige 99% das buscas em 250 ms e 95% dos lotes em 3 s em cada rodada. |
| Falhas e recuperação (M5) | Com dois gateways, perder um nó durante um fluxo, interromper a rede e o coordenador, drenar e restaurar capacidade. Verificar cotas, auditoria, cancelamento, ausência de repetição e tempo de recuperação. Ensaiar a [troca coordenada de geração](sql-gateway.md#coordinate-dedicated-pools-across-gateways) para cotas retidas. |
| Operação da configuração escolhida | Validar carga e snapshots representativos, duração das partidas e picos irregulares. Escolher reserva e limites por classe com custo e latência medidos. Confirmar alertas, drenagem e reversão antes da ativação gradual. |

Cada gateway no Kubernetes controla pools exclusivos. Assim, só o gateway
proprietário precisa confirmar a retirada de um worker. Em instalações
manuais com inventários sobrepostos, todos os gateways envolvidos precisam
confirmar a drenagem. O coordenador pode usar memória ou etcd. O journal
opcional recupera reservas gravadas quando há prova de encerramento.
O [risco residual aceito](sql-gateway-wave2.md#risco-residual-aceito)
exige um [procedimento de recuperação](sql-gateway-wave2.md#recuperação-de-cota-retida)
para concessões sem registro durável.

Iceberg/R2 com serviços reais e Flight SQL com afinidade têm critérios
próprios quando fizerem parte do ambiente escolhido. A execução de SQL
geral em vários nós permanece condicionada à [decisão da M8](sql-gateway-m8.md).

## Autoscaling exclusivo no Kubernetes

O gateway já lê o [inventário dinâmico](sql-gateway.md#change-workers-without-restarting-the-gateway)
e valida os workers. O [operador Kubernetes](../deploy/kubernetes/README.md)
implementa a escala por pool. Os [resultados locais de M9 a M12](sql-gateway-kubernetes.md)
distinguem os testes de funcionamento do aceite em máquinas independentes.
O [laboratório local](../deploy/scale/AUTOSCALE.md) fornece casos de teste
para as políticas de demanda, pressão e previsão. O produto tem um único
caminho de provisionamento pela API do Kubernetes. Ficam fora do escopo
uma camada genérica de provedores, o controle do Docker Engine e a
inicialização de processos locais pelo gateway.

### Entregas e critérios de aceite

| Marco | Entrega | Critério de aceite |
| --- | --- | --- |
| M9 | Operador Kubernetes, identidade dos Pods e inventário por pool | Com um gateway e dois pools, adicionar um Pod, registrar o ID, drenar durante um fluxo e retomar após reinício do operador sem duplicar workers. |
| M10 | Escala por demanda e capacidade física | Aplicar piso, máximo e reserva por pool. Demonstrar que o novo worker recebe consultas em outro nó e que falta de capacidade mantém a fila limitada. Depois, calibrar a previsão com tempos reais do cluster. |
| M11 | Alta disponibilidade e recuperação | Dois gateways drenam seus respectivos pools, preservam cotas e auditoria e se recuperam da perda de um nó ou do coordenador conforme o procedimento acordado. |
| M12 | Homologação multinó da M5 | Publicar vazão dentro do prazo, custo e tempo de recuperação para 1 a N workers com carga representativa, incluindo saturação e reversão. |

### Contrato do operador

1. Separar a decisão de escala do ciclo de vida do processo. Um único
   controlador por conjunto de pools reconcilia capacidade desejada,
   workers em partida, prontos e em drenagem. Reconciliar o estado
   existente ao reiniciar para evitar criar réplicas duplicadas.
2. Reservar previamente IDs, limites e certificados até o máximo de cada
   pool. Distribuir a mesma revisão e snapshot imutável. Cada worker
   precisa de DNS direto e certificado correspondente. A origem deve
   identificar uma única instância para preservar reservas e cancelamento.
3. Exemplo de expansão de dois para três workers de lote. O controlador
   publica a nova geração de `workers.json` e solicita a terceira réplica.
   O gateway verifica mTLS, identidade, revisão e disponibilidade antes
   de encaminhar novas consultas. As consultas em andamento continuam no
   processo original.
4. Na redução, retirar o ID do inventário e esperar o gateway responsável
   confirmar a geração. Em leitura posterior, exigir disponibilidade zero
   e zero reservas antes de parar a instância. Se faltar confirmação,
   manter o worker, suspender a redução e alertar o operador.
5. Usar um operador junto de cada gateway para ler as métricas de loopback
   e trocar o inventário local por renomeação atômica. O operador usa a
   conta de serviço do Pod para atualizar somente seus dois StatefulSets.
   O inventário sobrevive ao reinício do operador dentro do Pod. Um novo
   Pod lê as réplicas da API e inicia uma nova sequência de gerações.

### Ciclo de vida dos Pods

Um [operador](https://kubernetes.io/docs/concepts/extend-kubernetes/operator/)
gerencia um [StatefulSet](https://kubernetes.io/docs/concepts/workloads/controllers/statefulset/)
por pool, com DNS individual via Service headless. O ordinal identifica
o worker e determina o candidato à redução na ordem padrão. Retirar e
drenar o maior ordinal antes de diminuir `replicas`. Se estiver ocupado,
aguardar. Desabilitar outros escritores de réplicas nesse fluxo, inclusive
redução direta por HPA. Coordenar também atualizações e substituições
planejadas com a drenagem. Uma falha abrupta exige o procedimento de
recuperação da M5.

Separar prontidão do processo e elegibilidade no gateway para evitar
espera circular de DNS e registro. Aplicar permissões mínimas por namespace.
Medir agendamento, obtenção da imagem, montagem e verificação do snapshot
no tempo de partida. Tratar Pods sem capacidade disponível como pendentes.
O provisionamento de máquinas físicas ou virtuais pertence à infraestrutura
do cluster.

### Critérios de capacidade física

1. **Colocação.** Declarar pedidos de CPU, memória e armazenamento temporário por Pod,
   compatíveis com os limites do DuckDB e do processo. Usar
   [antiafinidade obrigatória por host](https://kubernetes.io/docs/concepts/scheduling-eviction/assign-pod-node/)
   entre workers pesados que precisem de máquinas distintas. Reservar nós
   para interativos quando for preciso isolar a disputa por disco ou rede.
   Confirmar a distribuição real dos Pods e a capacidade disponível. Um
   processo adicional no mesmo servidor pode aumentar a contenção.
2. **Expansão de nós.** Quando não houver nó elegível, manter o Pod
   pendente e usar [autoscaling de nós](https://kubernetes.io/docs/concepts/cluster-administration/node-autoscaling/)
   com Cluster Autoscaler ou Karpenter em um ambiente compatível. Medir
   desde o pedido de capacidade até o primeiro despacho. Incluir a criação
   da máquina, a obtenção de dados e o registro no gateway. Definir máximo
   de nós, orçamento e alerta de indisponibilidade. Se esse tempo exceder
   o prazo da consulta, manter capacidade aquecida. Aplicar os limites de
   fila e recusar excesso enquanto a capacidade ainda estiver indisponível.

No ensaio de aceite, saturar o host original, verificar que o worker novo
está em outro host e medir vazão dentro do prazo antes e depois. Repetir
com o limite de nós atingido e conferir fila, recusas e proteção da classe
interativa. Comparar também com um catálogo ou armazenamento saturado
para separar gargalos de computação e de acesso aos dados.

**Aceite do operador.** Começar por um gateway e dois pools. Demonstrar
expansão, redução durante streaming, reinício do controlador sem duplicação,
recusa de certificado ou revisão incorreta e interrupção da redução quando
as métricas desaparecem. Repetir com dois gateways antes de ativar HA.

## Sequência e decisões

| Ordem | Entrega | Dependência | Decisão para avançar |
| --- | --- | --- | --- |
| M3 | Admissão por classe e recuperação de workers | M2 aprovada | A carga pesada deixa capacidade para consultas interativas e as filas têm limites verificáveis. |
| M4 | Pools isolados, políticas e cotas | M3 | A mesma carga mista atende à meta interativa e à meta de progresso dos lotes com o mesmo orçamento de recursos. |
| M5 | Escala por pool e alta disponibilidade | M4 e ambiente multinó | Acrescentar máquinas aumenta a carga sustentável. Falhas de gateways mantêm as cotas e a auditoria. |
| M6 | Roteamento por custo, localidade e transporte | Medições de M5 | Habilitar separadamente as otimizações que melhorarem a métrica escolhida. |
| M7 | Piloto de trabalhos particionados | Evidência de que um trabalho ultrapassa a capacidade de um único nó e fonte com snapshot comum | O resultado equivale ao do DuckDB local, respeita a política e tolera falhas parciais. |
| M8 | Decisão sobre execução SQL distribuída | Resultados da M7 e casos reais sem solução | Aprovar uma proposta de arquitetura e custo antes de investir em um executor distribuído. |

M3 a M5 formam a sequência principal. M6 reúne opções independentes. M7 e M8 são investigações condicionais. Uma otimização descartada na M6 não bloqueia o piloto da M7.

## M3 — capacidade sob carga mista

| Frente | Entrega verificável |
| --- | --- |
| A5 | Filas limitadas por classe e por identidade, prazo desde a chegada, cancelamento na fila, reservas mínimas e divisão justa da capacidade excedente. Uma fila cheia não consome o orçamento das demais. |
| A6 | Registrar a instância e o estado de cada execução. Reconciliar cancelamentos e remover workers sem repetir operações de conclusão incerta. |
| S5 | Descoberta autenticada, expiração de nós, revisão de configuração e drenagem. Rejeitar atualizações antigas de uma instância substituída. |
| S6 | Gerador de carga com taxa de chegada controlada e métricas de fila, ocupação, tempo até o primeiro e o último byte, cancelamentos e recusas por classe. |

### Experimento de aceite da M3

Nos [ensaios locais da M3](sql-gateway-m3.md), a reserva interativa permitiu concluir 60 de 60 buscas em até 100 ms e os seis lotes em cada perfil de carga. No ensaio de CPU, o tempo mediano para terminar o par de lotes passou de 2,06 s para 3,95 s. A M4 deve medir o progresso de ambas as classes ao definir o orçamento de cada pool.

Repetir o [ensaio de CPU da M2](sql-gateway-m2.md#interferência-de-consultas-que-consomem-cpu) com dois workers de um slot e dois lotes. No pool compartilhado saturado, as 60 buscas curtas receberam 503. A referência com um slot livre foi de 60 em 60 concluídas em até 100 ms.

1. **S6** automatiza a referência antes de alterar o roteamento e mede novamente a latência isolada no host do teste. Usar como meta inicial local as 60 buscas em até 100 ms, incluindo espera, e a conclusão de todos os lotes. Se o ambiente não atingir a referência isolada, registrar nova meta antes da comparação.
2. **A5** reserva um slot para cada classe. Com o mesmo orçamento, o segundo lote deve aguardar sem ocupar um worker. Medir o aumento da espera e do tempo para concluir os dois lotes. Confirmar que uma fila de lotes cheia não recusa uma busca com reserva disponível.
3. **A6 e S5** retiram um worker durante o teste. Se a capacidade saudável cair abaixo da soma das reservas, sinalizar a degradação e respeitar o limite físico. Verificar cancelamento, drenagem e recuperação sem duplicar trabalho.
4. Repetir com leitores lentos, pressão de memória e spill em disco. Registrar separadamente a interferência de cada recurso. Usar os resultados para definir os limites e o orçamento dos pools da M4.

## M4 — governança e isolamento

Os [resultados da M4](sql-gateway-m4.md) confirmam 60 de 60 buscas no prazo e seis lotes concluídos por perfil, com cotas e cgroups separados no host de referência. A troca de política envolve uma interrupção coordenada. A M5 deve preservar as cotas quando houver mais de um gateway.

- **A7 e S7** implementam o roteamento por Rego, as configurações e os exemplos. Começar com classes interativa e lote. A política determina quais pools a identidade pode usar. O custo estimado pode restringir uma escolha autorizada. Aplicar limites reais de CPU, memória e armazenamento temporário nos processos ou contêineres.
- **A8 e S8** implementam a reconciliação das cotas após a inspeção, a recarga coordenada e a verificação de isolamento. Preservar o limite do ator entre sujeitos delegados e entre pools. Rejeitar revisões divergentes. Não permitir que uma troca de pool amplie permissões.
- **Aceite** — incluir uma consulta cara originada por um dashboard, um usuário com muitas consultas pequenas, agentes com identidades delegadas e um lote contínuo. Confirmar o limite por identidade, progresso dos lotes e o mesmo resultado protegido em cada pool elegível.

## M5 — capacidade adicional, dados e disponibilidade

O [relatório local](sql-gateway-m5.md) reúne as medições, os procedimentos de falha e as condições para avançar à M6. O [controlador](../deploy/scale/AUTOSCALE.md) gerencia um gateway. A [coordenação de cotas](sql-gateway.md#coordinate-dedicated-pools-across-gateways) e a [afinidade Flight](sql-gateway-flight.md) têm exercícios próprios.

1. **Preparação dos dados.** Medir tempo de entrada de um worker, bytes lidos para verificar snapshots e tempo até a primeira consulta. Prototipar um manifesto autenticado que permita ao gateway verificar versões sem ler os dados completos. Cada worker continua responsável por verificar os dados que serve. Manter a verificação integral enquanto o manifesto não oferecer garantias equivalentes.
2. **Iceberg e R2.** Criar um piloto de leitura separado, com catálogo e credencial restritos, revisão das proteções para varreduras remotas, snapshot identificado e orçamento de defasagem do cache. Medir bytes remotos, requisições ao catálogo e custo por consulta válida. Não flexibilizar o contrato de snapshots locais para habilitar esse piloto.
3. **S9 e S10.** Escalar cada pool por espera, recusas e pressão de recursos. Medir o tempo de provisionamento contra a duração das rajadas. Manter capacidade aquecida se o provisionamento chegar tarde. Comparar dois ou mais hosts, falhar um nó durante o streaming e drenar outro durante a redução de capacidade.
4. **A9 e A10.** Coordenar cotas antes de expor vários gateways. Simular partições e perda do coordenador. Para Flight SQL, validar sessão, ticket, identidade e cancelamento quando chamadas sucessivas chegam a gateways diferentes.

**Aceite** — publicar a maior taxa de chegada que ainda cumpre as metas de cada classe, o custo por mil consultas válidas e o tempo de recuperação. Comparar custo e vazão com o mesmo conjunto de dados, clientes e política. Identificar se o limite passou para o catálogo, a rede ou o gateway.

## M6 — otimizações guiadas por evidência

O [relatório de validação](sql-gateway-m6.md) registra a decisão de manter os padrões. O [ensaio de roteamento](../deploy/scale/ROUTING.md) permite observar preferências antes de aplicá-las. O [laboratório de transporte](../tools/transport/README.md) é independente do gateway.

| Hipótese | Experimento | Condição para desativar |
| --- | --- | --- |
| Histórico melhora a escolha do worker | Agrupar consultas por estrutura normalizada, versão dos dados e classe. Registrar duração, bytes, memória e spill quando disponíveis. Primeiro simular decisões sem alterar o destino. Comparar parâmetros de custos diferentes e consultas inéditas. | Piora de p99, concentração em um nó, baixa confiança ou histórico desatualizado. Voltar à ocupação relativa. |
| Afinidade reduz leituras remotas | A12 compara cache quente e frio por snapshot, com limite de carga e escolha apenas entre workers autorizados. | Ganho de I/O acompanhado de fila excessiva ou dados fora da tolerância de atualização. |
| O transporte limita a vazão | A11 e S11 comparam HTTP e gRPC/Arrow IPC com os mesmos formatos, limites e clientes lentos. Medir CPU e memória do gateway, banda e tempo até o último byte. | Resposta parcial tratada como sucesso, perda de cancelamento ou custo superior ao HTTP sem ganho mensurável. |
| Exportações ocupam capacidade interativa | Avaliar exportação assíncrona ou entrega direta apenas se a transferência dominar a ocupação. Exigir autorização vinculada à identidade e ao resultado, expiração, revogação, limpeza e auditoria. | Qualquer divergência de RLS, máscaras, limites ou permissões. Manter o tráfego pelo gateway. |

S12 documenta ativação, métricas e retorno ao comportamento anterior para cada opção. O histórico deve ter retenção limitada e separação por domínio de autorização. Não registrar SQL bruto, parâmetros, credenciais ou identificadores de consultas como dimensões do Prometheus.

## M7 e M8 — trabalhos em vários nós

**M7.** Começar por um trabalho explícito com partições disjuntas de um snapshot imutável. Usar contagens e somas inteiras com tipos e tratamento de overflow definidos. Comparar com uma execução local, incluindo nulos, partições vazias, filtros e máscaras. Limitar o paralelismo por trabalho para manter as reservas interativas. Cada partição tem identidade e resultado únicos. Duplicação, perda ou mudança de snapshot não podem produzir um sucesso parcial. Propagar cancelamento a todas as partições e auditar o trabalho e seus fragmentos.

**M8.** Avaliar separadamente joins distribuídos, redistribuição de dados, ordenação global, janelas, agregações distintas e recuperação de estágios. Comparar manter o executor local, integrar um executor existente ou construir um executor próprio. Registrar carga representativa, custo de rede e operação, equivalência dos resultados e riscos à autorização. Escritas distribuídas precisam de outra proposta de consistência e recuperação.

A [decisão da M8](sql-gateway-m8.md) é local e provisória. Para reabrir o investimento, registrar um lote real que exceda o limite de um worker e o custo medido entre máquinas independentes. Aplicar o [contrato de segurança proposto](sql-gateway-m8-safety.md) antes de qualquer troca de linhas entre nós.

## Registro obrigatório por entrega

O orquestrador registra revisão e topologia, recursos disponíveis, conjunto de dados, taxa de chegada, metas por classe, resultados, falhas e decisão. Fixar as metas após medir cada classe isoladamente e antes da comparação. Repetir os cenários pelo menos três vezes. No teste interativo, contar todas as chegadas programadas, inclusive descartes e recusas. No lote, medir trabalho concluído e maior espera. Não aceitar melhora na latência obtida à custa de impedir o processamento de lotes.

As tarefas A usam `gpt-6.3-astra` e as tarefas S usam `gpt-6.2-sol`. Planejar até quatro frentes independentes por vez. Os testes unitários, a revisão de qualidade e os controles de segurança seguem a [rotina de integração](sql-gateway-plan.md#validação-de-cada-entrega). A aprovação de um marco exige evidências do orquestrador.
