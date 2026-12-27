# Laboratório de operação do Curral

Este laboratório usa um cluster kind descartável com três nós de execução,
dois gateways com pools exclusivos e um coordenador de cotas. Cada nó é
um contêiner Podman rootless na mesma máquina. O [chart Helm](../../charts/curral/README.md)
é o mesmo usado no procedimento externo. A pasta de snapshots montada nos
nós e os volumes de auditoria locais pertencem ao ensaio.

## Validar o perfil gerado pelo CLI

Em uma instância nova do laboratório, execute na raiz do repositório

```sh
export LAB_INSTANCE=perfil
make lab-up lab-profile lab-status
make lab-uninstall lab-down lab-report
unset LAB_INSTANCE
```

O alvo `lab-profile` prepara o armazenamento e os certificados locais,
executa `curral init --profile kubernetes` com o binário da imagem, cria um
snapshot sintético de dois pedidos e instala o perfil com o Helm. Ele usa
somente os arquivos de `config/` para o Secret da aplicação. A senha inicial
fica fora do Secret. O ensaio verifica a montagem de `gateway.yaml` e
`worker.yaml`, a prontidão dos dois pools e uma consulta HTTPS autenticada.
O relatório registra a quantidade de linhas e os arquivos usados.

Esse perfil usa um gateway. Reserve outra instância para os ensaios com
dois gateways descritos abaixo. Se uma instalação parcial impedir a
desinstalação, use `make lab-down` na mesma instância descartável.

## Primeiro deploy

Use a raiz do repositório no Linux amd64, em sessão de usuário com systemd,
cgroups v2, Python 3.11+, GNU Make, Podman rootless, OpenSSL, curl e tar.
A construção das imagens e o primeiro uso das ferramentas exigem acesso
à rede. O perfil de armazenamento usa também `uv`, CPython 3.12 e o espaço
indicado no [guia de armazenamento](storage/README.md).

```sh
make lab-up
make lab-seed
make lab-deploy
make lab-status
make lab-smoke
```

1. `lab-up` baixa kind, kubectl, Helm e o manifesto do cert-manager
   com hashes fixados. Cria o cluster, constrói as imagens, carrega-as
   nos nós e extrai o binário exato para as referências locais.
2. `lab-seed` cria chaves, certificados de um dia, políticas e 100 mil
   linhas de teste. Repetir o comando preserva as identidades existentes.
3. `lab-deploy` inclui o seed básico se necessário. Instala a release de
   cotas, obtém a época, instala os gateways e consulta ambos por TLS.
   Repetir verifica o estado existente. O comando não troca a versão ativa.
4. `lab-status` mostra o caminho do kubeconfig privado, o contexto, as
   releases, os Pods e os PVCs. Espere sete Pods prontos em repouso.
5. `lab-smoke` exige um lote longo, outra consulta de lote no worker
   adicional, uma resposta interativa e recusa 429 da mesma identidade
   no outro gateway. Aguarda a redução e a remoção do Pod extra.
   Ajuste `LAB_ROWS` se a consulta terminar antes da expansão ou levar
   mais de 60 segundos. Os dados têm até 100 mil linhas.

A pasta privada fica em `~/.cache/curral-lab-<id-do-checkout>`. O
kubeconfig do usuário fica fora da execução. Os comandos de gestão
validam o identificador do contêiner de controle e a integridade do
kubeconfig. Use o mesmo checkout e usuário do início ao fim. Para um
segundo laboratório independente, use `export LAB_INSTANCE=drills` em
outro terminal antes de começar e mantenha esse valor até o respectivo
`lab-down`. Cada instância aloca outro cluster e compete pelos recursos
da máquina. Há um bloqueio exclusivo por instância.

## Exercícios de gestão

Execute as etapas que deseja medir, uma por vez e sem clientes externos.
Apenas os comandos do laboratório devem escrever nesses recursos.

| Comando | O que observar |
| --- | --- |
| `make lab-manual` | Executa o [fluxo manual](../cluster/MANUAL.md) fora do cluster com o binário e a imagem da mesma revisão. Registra um worker Podman e um nativo, verifica autenticação, duplicatas, auditoria e drenagem. |
| `make lab-observe` | Inicia Prometheus e Grafana no loopback, verifica os dois alvos, as regras, o painel e a consulta via datasource. Use `LAB_DASHBOARD=1` para mantê-los abertos até Ctrl+C. [Detalhes](observe/README.md). |
| `make lab-certificates` | Instala cert-manager, cria uma CA exclusiva do laboratório, força a reemissão da folha pública com uma nova chave e substitui os gateways sequencialmente. Verifica o certificado efetivamente servido e consulta o Service por DNS. |
| `make lab-upgrade` | Desativa a previsão em uma revisão Helm, aplica a mudança aos Pods, faz rollback e verifica a configuração nos processos e a continuidade da auditoria. Usa o mesmo binário. |
| `make lab-access` | Verifica seis decisões RBAC, registra se o CNI aplicou uma NetworkPolicy de isolamento e troca temporariamente um certificado de worker por outro com SAN incompatível. |
| `make lab-admin` | Verifica os sete comandos de leitura, a prévia sem alteração, a subida de um para dois workers, a drenagem, a volta ao controle automático e a remoção de um alvo manual inválido. |
| `make lab-peer` | Ocupa o worker de lote e envia outra consulta ao mesmo gateway. Confirma o atendimento pelo segundo gateway, o limite global e a disponibilidade interativa. |
| `make lab-ha` | Troca as releases do laboratório pela instalação conjunta com dois coordenadores e um etcd, reduz e restabelece a coordenação, interrompe o armazenamento e restaura o perfil em memória. |
| `make lab-recovery` | Interrompe uma exportação, exige a recuperação de uma única reserva com prova do encerramento anterior e consulta novamente com a mesma identidade pelo outro gateway. |
| `make lab-coordination` | Inicia um etcd local temporário com mTLS e dois processos de coordenação. Verifica limites globais, persistência após reinício e bloqueio quando o armazenamento cai. |
| `make lab-chaos` | Simula indisponibilidade de agendamento, reinicia um gateway, interrompe o worker de um fluxo NDJSON, substitui o coordenador e testa a recuperação em uma nova época. |
| `make lab-reinstall` | Fecha os conjuntos de forma coordenada, reinstala ambas as releases e confirma que o primeiro pedido auditado em cada gateway sobreviveu. |
| `make lab-uninstall` | Remove as releases Curral. O cluster, a entrada privada do laboratório, o cert-manager e os volumes permanecem para reinstalação. |

O laboratório ativa [encaminhamento entre gateways](../../docs/sql-gateway-peer.md)
com credenciais sintéticas e [recuperação por prova de encerramento](../../docs/sql-gateway-recovery.md).
Ambos precisam de configuração explícita em outras instalações.
Em `lab-ha` e `lab-coordination`, use `LAB_ETCD_BIN` para indicar o binário
Linux amd64 do etcd 3.6.5 ou permita baixar a versão fixada. O laboratório
verifica o SHA-256. O ensaio com um membro mede a perda do armazenamento
inteiro e a recuperação do volume. Para medir perda de quórum parcial
são necessários vários membros.

Em `lab-access`, confira `network_policy_isolation_observed` mesmo quando
o comando terminar com sucesso. O valor indica se uma nova conexão TCP
ao worker foi bloqueada durante a política de isolamento. O campo
`network_policy_endpoint_withdrawn` mostra se o Service retirou o gateway.
`network_policy_query_status` registra o resultado de uma consulta direta
pelo gateway afetado. Conexões já estabelecidas podem continuar válidas.
Não conte com isolamento quando o teste de conexão retornar falso para
o bloqueio. O teste usa o CNI que acompanha o cluster.

Em `lab-chaos`, o cliente lê a primeira linha e pausa a leitura enquanto
o Pod é removido. A rotina confirma no runtime do nó que o contêiner
antigo saiu. A recuperação depende de um registro de
instância por ordinal no PVC local e do bloqueio exclusivo desse arquivo.
O ensaio exige que os processos dos gateways e das cotas permaneçam os
mesmos até o fim dessa verificação. A troca do coordenador em memória
é uma falha separada e exige reinstalação coordenada. Execute somente
em laboratório criado com a versão atual do chart e do binário.

O operador controla as réplicas dos workers. Uma atualização de template
com `OnDelete` não reinicia os Pods. Alterações de binário, mapa, políticas,
catálogo ou snapshot podem mudar a revisão compartilhada. A troca exige
encerrar a geração antiga e iniciar um coordenador com nova época, inclusive
para rollback. Nunca execute os ensaios de falha em infraestrutura de clientes.

## Onda 1 · Resiliência e capacidade

Use clusters descartáveis sem clientes externos. Os exercícios verificam o
contexto privado e fazem alterações reais nos Pods, nas releases ou na rede.
O operador precisa conseguir ler estatísticas dos nós pelo kubelet apenas
para a medição de capacidade. As contas dos gateways mantêm o RBAC anterior.

```sh
make lab-up lab-deploy lab-certificates
make lab-quorum lab-pressure
make lab-node-loss lab-partition lab-failures
make lab-matrix LAB_ROUNDS=3 LAB_SECONDS=5
make lab-capacity LAB_ROUNDS=3 LAB_SECONDS=5
make lab-smoke LAB_ROWS=65000
make lab-peer
make lab-report
make lab-uninstall lab-down
```

- `lab-quorum` usa [três membros etcd locais](coordination/README.md) em
  loopback. `lab-pressure` cria processos independentes com limites pequenos
  no DuckDB. Exige systemd de usuário e a extensão httpfs de DuckDB 2.0.1
  Linux amd64 no cache padrão ou em `LAB_PRESSURE_HTTPFS`. O hash é conferido.
- `lab-node-loss` pausa um nó kind de execução que não hospeda o coordenador
  e o retoma após observar a retirada dos endpoints afetados. Verifique
  `surviving_endpoints`. Zero indica interrupção total durante a falha,
  mesmo se a recuperação concluir. Não simula migração de volume local.
- `lab-partition` exige um CNI que aplique NetworkPolicy. Compara uma conexão
  nova ao worker, o tráfego já estabelecido e um gateway reiniciado enquanto
  a política continua aplicada. `lab-failures` interrompe dois workers ocupados
  e depois um gateway. Solicita capacidade adicional pela CLI para verificar
  as cotas sem bloquear na fila. Pode reinstalar o perfil em memória.
- `lab-matrix` mede o servidor local e um gateway com um, dois e quatro
  workers compartilhados. Os servidores são processos locais estáticos.
  `lab-capacity` reinstala o chart para comparar seis configurações de pools
  dedicados via Service. Termina no perfil padrão com dois gateways e previsão.
  O nome e o histórico das releases podem mudar. Os PVCs de auditoria persistem.
- Use as mesmas taxas nos dois comandos. O padrão é `LAB_INTERACTIVE_RPS=20`
  e `LAB_BATCH_RPS=3`. A duração é por rodada e por perfil. Escolha de uma
  a dez rodadas e no máximo 20 mil chegadas por perfil Kubernetes.
  Leia `results/matrix.json` e `results/capacity.json` antes de repetir.
  Execute os ensaios em série e mantenha o host livre de builds concorrentes.
- `lab-smoke` mantém um lote ativo para medir a expansão e a retirada do
  worker extra. `lab-peer` força a saturação de uma vaga e verifica o
  encaminhamento ao outro gateway. Consulte os [resultados e limites da Onda 1](../../docs/sql-gateway-wave1.md).

Para comparar a disponibilidade com grupos isolados, crie outra instância.
A configuração do cluster fica registrada depois do primeiro `lab-up`.

```sh
export LAB_INSTANCE=isolado
LAB_ISOLATE_SHARDS=1 make lab-up
make lab-deploy lab-node-loss lab-report
make lab-uninstall lab-down
unset LAB_INSTANCE
```

Esse perfil cria quatro nós de execução e aplica `gateway.isolateShards=true`
na instalação padrão. Cada conjunto de gateway e workers ocupa nós distintos
do outro conjunto. Os nós ainda compartilham uma máquina física.

## Onda 2

O replay roda sem cluster e aplica a política Kubernetes sobre uma fila
sintética com relógio virtual. O exercício seguinte exige uma instalação
nova em Linux, com volumes privados e um CNI que aplique NetworkPolicy.

```sh
export LAB_INSTANCE=onda2
make lab-burst-replay
make lab-up
LAB_GATEWAY_JOURNAL=1 make lab-deploy
make lab-gateway-recovery lab-smoke lab-recurring
make lab-uninstall lab-down lab-report
unset LAB_INSTANCE
```

- `lab-gateway-recovery` interrompe uma exportação, isola o worker e
  substitui o gateway. Exige uma reserva pendente, 429 para a identidade
  ocupada no par e 200 após a reconexão, com o mesmo worker e coordenador.
  Se falhar, preserve o ambiente para diagnóstico. O teste não troca a época.
- `lab-recurring` usa o segundo gateway. Injeta quatro pares de lotes
  espaçados por 72 s e faz uma consulta interativa em cada rodada. O
  segundo lote utiliza uma CTE para permanecer no grupo local. A medição
  inclui port-forward. Espere cerca de cinco minutos. Mantenha o host
  livre de outras cargas para comparar latências.
- Em `results/recurring.json`, verifique `forecast_starts` e a capacidade
  imediatamente antes de cada chegada. É possível concluir as consultas
  sem antecipação. Para repetir com histórico limpo, use outra instância.
  `LAB_GATEWAY_JOURNAL=1` vale na instalação da aplicação. Executar
  `lab-deploy` em uma release existente preserva a configuração anterior.

Veja os [resultados e limitações da Onda 2](../../docs/sql-gateway-wave2.md).

## Medições

```sh
make lab-benchmark LAB_SECONDS=20
make lab-burst LAB_SECONDS=30
make lab-certificates
make lab-service LAB_SECONDS=30
make lab-arrivals LAB_SECONDS=30 LAB_INTERACTIVE_RPS=20 LAB_BATCH_RPS=3
make lab-stability LAB_SECONDS=600
make lab-storage LAB_GB=1
make lab-data
```

- O [driver](load/README.md) mede respostas válidas, percentis e recusas.
  O benchmark passa por standalone, workers compartilhados, dedicados
  e um gateway no Kubernetes. `LAB_SECONDS` vale por cenário.
- `lab-burst` concentra 20 interativas, três lotes e duas exportações
  em um gateway via port-forward. `lab-service` usa um cliente efêmero
  no cluster e 25 chaves distintas pelo Service. Execute `lab-certificates`
  antes deste último para instalar o SAN do Service. Os caminhos, recursos
  do cliente e custos de transporte diferem. Uma rajada com 503 encerra
  o alvo com erro e conserva o relatório. Continue as demais etapas
  separadamente. Não use o resultado como medida de capacidade física.
- `lab-arrivals` programa chegadas independentes por classe pelo Service
  após `lab-certificates`. Usa 20 identidades interativas e três de lote
  em rodízio, até 100 mil chegadas por rodada. A meta exige 99% de respostas
  interativas corretas em 250 ms e 95% de lotes corretos em 3 s, a partir da
  chegada programada. Recusas e atrasos entram no denominador. Confira
  `results/arrivals.json` mesmo se o comando terminar com erro.
- `lab-stability` dura 600 segundos por padrão. Cada janela aceita entre
  1 e 3.600 segundos. Avalie as séries temporais do JSON junto com os
  percentis. Um resultado válido pode ainda violar o objetivo de latência.
- `lab-storage` cria dois snapshots com PyIceberg em MinIO, verifica uma
  interrupção e materializa o segundo em DuckDB. `lab-data` verifica o
  digest, troca catálogo e política com uma nova época, confere contagem
  e soma pelos dois gateways e retorna à revisão original. Essa etapa
  relê o snapshot em cada processo e precisa de espaço para uma cópia.
  O acesso S3 fica na etapa de materialização. A consulta do gateway
  usa o snapshot fechado. Não aplique as medidas de I/O a R2.

## Relatórios e encerramento

```sh
make lab-report
make lab-down
```

O relatório Markdown e o histórico de tentativas ficam em `results/` na
pasta privada. Os JSONs detalhados de cada cenário representam a última
execução. Arquive-os antes de repetir uma comparação. As chaves, arquivos
DuckDB e o kubeconfig ficam em `live/`. Ao terminar, `lab-down` remove o
cluster e os dados transitórios da instância selecionada. Ferramentas
verificadas, relatórios e caches de dependências ficam disponíveis para
o próximo uso. O alvo de limpeza é destrutivo para o laboratório.

Se uma verificação falhar, use `make lab-status` e confira os eventos no
contexto indicado. Um PVC local pode manter um worker preso a um nó
indisponível. Certificados vencidos, estado parcial ou uma interrupção
durante a troca de revisão podem exigir recriar o laboratório. Confira o
nome antes da remoção. Não reutilize chaves de ensaio em outro ambiente.
Consulte os [resultados e pontos de fricção](../../docs/sql-gateway-lab.md).
