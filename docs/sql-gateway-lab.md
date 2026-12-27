# Gateway SQL — ensaio de deploy e operação local

Em 27/12/2026 fizemos a jornada sobre a base `c035bdb`, com o chart e o
[laboratório](../deploy/lab/README.md) deste checkout. O gateway continua
**experimental**. O caminho de instalação funcionou, mas houve recusas por
capacidade e uma falha do coordenador impediu a admissão nos dois gateways.

Usamos dois clusters kind descartáveis na mesma máquina Linux, cada um
com um plano de controle e três nós workers, via Podman rootless.
Cada implantação tinha dois gateways, dois pools exclusivos por gateway,
um coordenador de cotas e dados sintéticos. A escala automática altera
réplicas de workers no Kubernetes. Adicionar máquinas ao cluster depende
da infraestrutura. Cada consulta continua em um único worker.

## Jornada verificada

| Etapa | Evidência local |
| --- | --- |
| M13 · Revisão | A [análise estática](sql-gateway-review-local.md) identificou a dependência entre revisão, época e admissão. Os exercícios abaixo verificaram o efeito de uma nova época e da troca de snapshot. |
| M14 · Instalação | [Chart Helm](../charts/curral/README.md) em duas releases. Instalamos cotas primeiro, lemos a época e instalamos a aplicação. Os dois endpoints responderam a consultas TLS interativas e de lote. |
| M15 · Gestão | Sob lote ativo, o pool passou de um para dois workers em 8,691 s na primeira execução e 4,187 s na segunda. O gateway aceitou outro lote, manteve a consulta interativa e respondeu 429 à mesma identidade pelo outro gateway. Voltou a um worker na geração 3. Na [operação manual](../deploy/cluster/MANUAL.md), registramos e drenamos um processo nativo e um contêiner Podman, rejeitamos duplicata e obtivemos 401 sem credencial. O socket Docker estava inacessível. |
| M16 · Dados | Em MinIO e Iceberg, criamos dois snapshots por perfil, com 30 e 300 Parquets na versão final de 1 e 10 GB, respectivamente. O DuckDB local respondeu durante a interrupção de MinIO. A recuperação preservou manifestos e resultados. |
| M17 · Observação | Prometheus 3.5.0 coletou os dois alvos. Grafana 12.3.1 retornou as mesmas amostras pelo datasource do painel de oito visualizações. As três regras estavam inativas. Entrega de notificações externas ficou fora do ensaio. |
| M18 · Manutenção e falhas | O cert-manager reemitiu o certificado público com chave nova. Ambos os gateways o serviram e seis consultas pelo DNS do Service passaram. O upgrade de configuração desligou a previsão, o rollback a reativou e a auditoria preservou o primeiro pedido dos dois gateways. O ciclo Helm 1 → 2 → 3 levou 81,905 s com o mesmo binário. |
| M19 · Concorrência | Os cenários de três clientes completaram sem falhas. As duas rajadas de 25 identidades no gateway acessado diretamente registraram HTTP 503. |
| M20 · Estabilidade | Em 600,08 s, validamos 9.338 consultas interativas, 2.211 lotes e 8.416 exportações, sem falhas. A janela é configurável até uma hora. |

### Publicação e reversão dos dados

O PyIceberg resolveu os Parquets em MinIO com catálogo SQLite. As consultas
dos gateways usaram o arquivo DuckDB materializado e fechado para escrita.
Confirmamos contagem e soma por gateway, com quatro consultas por perfil.
Preservamos o primeiro pedido auditado em cada gateway após o rollback.

| Perfil | Linhas | Soma em centavos | Troca de revisão | Reversão |
| --- | ---: | ---: | ---: | ---: |
| 1 GB | 244.141 | 146.301.970 | 32,44 s | 31,23 s |
| 10 GB | 2.441.407 | 1.463.502.821 | 32,82 s | 19,46 s |

Os tempos incluem a retirada da versão anterior e a instalação até os
testes de prontidão. A preparação do arquivo e a conferência do digest
antecedem a troca. Só a verificação dos arquivos de 10 GB na partida levou
11,89 s e 11,45 s nos gateways. Não houve controle de cache de disco.

## Carga medida

Cada linha abaixo é uma rodada. Os três clientes faziam uma requisição
por vez, um por classe. Os percentis em ms consideram apenas sucessos.
O total por segundo conta resultados validados. A comparação muda CPU,
transporte, TLS, cotas e processos. O gerador compartilha a máquina com
os clusters e parte dos testes. Use estes números para reproduzir o
comportamento do laboratório, sem extrapolar ganho de escala.

| Caminho | Janela | Válidas/s | p95 interativo | p95 lote | p95 exportação |
| --- | ---: | ---: | ---: | ---: | ---: |
| Standalone | 20 s | 49,48 | 12 | 130 | 20 |
| Workers compartilhados | 20 s | 46,69 | 24 | 279 | 39 |
| Pools dedicados | 20 s | 32,60 | 21 | 281 | 278 |
| Kubernetes com port-forward | 20 s | 39,84 | 55 | 302 | 134 |
| Kubernetes com port-forward | 600 s | 33,27 | 124 | 461 | 152 |

Na rajada, 20 clientes interativos, três de lote e dois de exportação
usaram 25 chaves. Cada janela durou 30 segundos. O cliente pelo Service
rodou dentro do cluster com limite de um núcleo. O outro usou port-forward
para um gateway. O ritmo de envio depende das respostas e das pausas por
recusa, por isso cada caminho ofereceu uma carga diferente.

| Caminho | Válidas | HTTP 503 | p95 interativo | p95 lote | p95 exportação |
| --- | ---: | ---: | ---: | ---: | ---: |
| Um gateway, primeira rodada | 1.790 | 50 | 589 | 938 | 843 |
| Service, primeira rodada | 1.193 | 0 | 1.077 | 1.615 | 2.078 |
| Service, segunda rodada | 2.972 | 0 | 132 | 337 | 223 |
| Um gateway, segunda rodada | 2.951 | 8 | 98 | 307 | 306 |

A auditoria atribuiu as 50 e 8 recusas interativas à falta de capacidade.
As duas execuções de `lab-burst` terminaram com erro, como previsto pelo
critério de zero falhas. O p95 de 98 ms exclui as oito recusas.
Mesmo sem erros pelo Service, a primeira rodada excedeu a referência
de [99% das interativas corretas em até 250 ms](sql-gateway-m5.md).
Na segunda rodada, após encerrar o outro cluster, os testes Go e a geração
de dados, o Service entregou 98,97 respostas válidas por segundo com p99
interativo de 200 ms. Reinstalamos a aplicação entre os caminhos da segunda
rodada para voltar ao mínimo de réplicas. Há várias mudanças simultâneas e
o modelo de chegada difere da M5. Os números não isolam o efeito de cada
mudança nem certificam a capacidade em produção.
Os [resultados resumidos](sql-gateway-lab-results.json) preservam as
contagens e os percentis por classe.

## Atritos para priorizar

1. **P0 · Recuperação de cotas e operações interrompidas.** A leitura
   foi interrompida após 4.581.105 de 10 milhões de linhas. O processo
   antigo já havia saído, mas a reserva continuava ativa. Mantivemos os
   clientes fora durante a recuperação. A troca de época retirou os dois
   gateways do Service e ambos responderam 503 em acesso direto. A partir
   daí, a reinstalação conjunta levou 34,04 s e preservou o primeiro pedido
   auditado por gateway. O tempo exclui a detecção e a investigação.
   Uma tentativa com 50 milhões de linhas levou o worker ao limite de
   768 MiB e o Kubernetes registrou `OOMKilled`. Mesmo após o reinício,
   uma reserva permaneceu ocupada. O operador precisa conseguir distinguir
   execução ativa de resultado incerto, reconciliar auditoria e processo e
   recuperar a geração sem repetir a consulta.
2. **P0 · Isolamento de rede.** O kindnet bloqueou uma conexão TCP nova
   ao worker sob a NetworkPolicy temporária. Durante os 25 segundos de
   observação, o gateway permaneceu no Service. Medir separadamente as
   conexões persistentes e o estado de prontidão antes de depender da
   retirada de tráfego. Com SAN de worker incorreto, o gateway afetado
   saiu do Service e respondeu 503, enquanto o outro respondeu 200. As
   seis verificações RBAC confirmaram que as duas contas não podiam ler
   Secrets e só alteravam a escala do pool de lote sob sua gestão.
3. **P1 · Latência e distribuição.** Investigar por classe e gateway as
   filas, a capacidade ociosa em outro pool e o tempo para um novo Pod
   estar apto. Comparar reserva aquecida e previsão com taxa de chegada
   fixa. Uma partida de 8,691 s já ultrapassa uma rajada de 5 s.
4. **P1 · Atualização e reversão.** `OnDelete` deixa processos antigos
   em execução até a substituição explícita. Uma troca de revisão exige
   nova época coordenada. Mostrar a versão ativa por Pod, o progresso de
   drenagem e o caminho de recuperação caso a instalação pare no meio.
   Automatizar também a rotação mTLS interna. O ensaio reemitiu a folha
   pública e substituiu os Pods em sequência.
5. **P1 · Dados e volumes.** PVCs de auditoria locais prendem Pods ao nó.
   Um worker ficou pendente quando impedimos o agendamento ali. O segundo
   gateway continuou respondendo. Medir tempo de leitura inicial por
   processo e prever espaço para cópia, WAL e temporários. O primeiro
   carregamento de 10 GB em uma transação esgotou o limite de temporários.
   Com lotes de até oito arquivos, checkpoints e memória de 1.536 MB, a
   materialização levou 523 s e produziu um arquivo de 11,13 GB. No kind,
   o `hostPath` compartilha o disco do host. O tamanho nominal do PVC de
   teste não limita o arquivo nem comprova a capacidade de um volume CSI.
6. **P2 · Primeira instalação.** Dependências de Linux com sessão systemd,
   cgroups v2, Podman rootless, acesso aos registros e certificados de um
   dia dificultam reproduzir o ensaio. Antecipar o diagnóstico e indicar
   explicitamente o que uma reinstalação preserva. Os relatórios por
   cenário são substituídos a cada rodada, enquanto o diário preserva
   o histórico de tentativas.

## Verificações de qualidade e segurança

- A suíte Go com `duckdb_arrow` e detector de corridas, os sete pacotes
  da configuração sem Arrow, `go vet` nas duas configurações e a verificação
  dos módulos passaram. O `govulncheck` não reportou vulnerabilidades para
  a configuração com Arrow. Também passaram os exercícios de referência
  SQL, roteamento heterogêneo e perda de um fragmento de job.
- A verificação do chart comparou cinco renderizações com os objetos de
  referência e rejeitou 13 configurações inválidas. As verificações de
  acesso e recuperação foram executadas somente nos clusters descartáveis.

## Evolução após o ensaio

Os resultados acima descrevem a versão usada na primeira campanha.
Veja as [mudanças M21 a M27 e a repetição dos ensaios](sql-gateway-operations.md)
para saber quais procedimentos mudaram.

## Aceite fora do laboratório

Repetir com gerador separado, nós físicos independentes, armazenamento
e CNI do ambiente de destino, carga anonimizada representativa e uma
versão de binário diferente para a reversão. Medir a curva de capacidade
de 1 a N workers, custo, indisponibilidade e recuperação sob falha real
de nó e rede. Os perfis de 50, 100 e 250 GB estão disponíveis para ensaios
maiores. Os testes locais não avaliaram R2, provisionamento de máquinas
nem execução distribuída de uma consulta. Ver o [roteiro de aceite](../deploy/kubernetes/ACCEPTANCE.md).
