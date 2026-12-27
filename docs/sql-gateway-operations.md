# Operação do gateway SQL · M21 a M27

A [Onda 1, M28 e M29](sql-gateway-wave1.md) dá continuidade aos ensaios
com perda de nós, cotas após interrupções e medições de capacidade.

O [primeiro ensaio](sql-gateway-lab.md) mostrou duas limitações que afetam
a experiência do cliente. A perda de um worker podia reter a cota do usuário,
e um gateway saturado podia recusar pedidos enquanto o outro tinha capacidade.
Cada consulta continua em um único worker. A expansão horizontal atende
consultas independentes. O [piloto particionado](sql-gateway-m7.md) segue
um caminho separado.

## Como ativar e verificar

| Entrega | Ação do operador | Verificação local |
| --- | --- | --- |
| M21 · Recuperação | Habilite [prova de encerramento](sql-gateway-recovery.md) com `workerFence=true` apenas com volume Linux exclusivo e persistente por worker. | `make lab-recovery` interrompe NDJSON, confere a saída do processo antigo no nó e reutiliza a cota pelo outro gateway. |
| M22 · Coordenação | Inicialize uma chave exclusiva no [etcd](sql-gateway-coordination.md) uma única vez. Configure os coordenadores com a mesma época. | `make lab-coordination` verifica a concorrência pelo mesmo saldo, a perda do emissor e a rejeição de épocas divergentes. |
| M23 · Roteamento | Ative [encaminhamento entre dois gateways](sql-gateway-peer.md) com `gateway.peerOverflow=true`. Exige pools distintos, mesma revisão e origem de cotas, TLS mútuo e confiança para compartilhar o token original. | `make lab-peer` exige um único salto sob saturação local e a conclusão da consulta encaminhada durante o lote original. |
| M24 · Capacidade | Acompanhe [fila, espera e tempo de partida](sql-gateway-scaling-v2.md) no operador Kubernetes. Defina mínimo e máximo por classe. | `make lab-smoke` exige expansão, atendimento, drenagem e retirada. O gatilho antecipado requer histórico de partidas. |
| M25 · Deploy | O [chart Helm](../charts/curral/README.md) suporta instalação conjunta com etcd já inicializado e emissão por cert-manager. | `make lab-ha` reduz os coordenadores, interrompe o armazenamento e restaura as releases originais. `make lab-certificates` exercita a folha pública. |
| M26 · Gestão | Use [`curral cluster`](sql-gateway-admin.md) com contexto, namespace e gateway explícitos. Confira a prévia e aplique com `--apply`. | `make lab-admin` observa o inventário, os Pods e a capacidade no gateway. Retorne ao operador com `scale --replicas auto --apply`. |
| M27 · Aceite local | Programe chegadas pelo Service com [taxas independentes](../deploy/lab/README.md#medições) e conte cada chegada no denominador. | `make lab-arrivals` exige 99% das interativas em 250 ms e 95% dos lotes em 3 s a partir do horário programado. |

O operador altera réplicas em StatefulSets. Para acrescentar máquinas físicas,
o cluster precisa ter capacidade livre ou provisionamento de nós configurado
à parte. A expansão fora do Kubernetes é [manual](../deploy/cluster/MANUAL.md).

## Reproduzir

Use o [laboratório descartável](../deploy/lab/README.md) sem tráfego externo.
Aguarde cada etapa. O exercício de alta disponibilidade troca releases e
recria o armazenamento temporário. O perfil padrão volta a usar cotas em
memória no fim.

```sh
make lab-up lab-deploy lab-admin lab-coordination
make lab-recovery lab-peer lab-ha
make lab-certificates
for rodada in 1 2 3
do
  make lab-arrivals LAB_SECONDS=30 LAB_INTERACTIVE_RPS=20 LAB_BATCH_RPS=3 || break
done
make lab-report
make lab-uninstall lab-down
```

O relatório inclui as tentativas que falharam. Arquive o JSON de cada
rodada se precisar dos histogramas de status e dos percentis completos.
O laboratório usa dados sintéticos e contêineres no mesmo host. Execute
medições de latência sem builds ou testes concorrentes.

## Resultados no kind local

Usamos dois gateways, pools exclusivos de um a dois workers por classe e
100 mil linhas no mesmo snapshot DuckDB. Cada gateway ocupou seu próprio
Pod e os três nós de execução compartilharam uma máquina. Os ensaios de
falha medem o caminho até a confirmação pelo cliente, incluindo sondagens
e encaminhamento de portas pelo kubectl.

- Na primeira interrupção o cliente expirou em 20 s. O gateway agora cancela
  a leitura do processo anterior quando o sucessor apresenta prova válida.
  Na repetição, a mesma identidade passou de HTTP 429 durante a exportação
  para 200 no outro gateway em 5,008 s após a remoção. A recuperação liberou
  uma única reserva sem reiniciar os gateways nem o coordenador. O cliente
  recebeu parte do NDJSON. Descarte respostas incompletas.
  Em `lab-chaos` o mesmo teste levou 4,562 s. Perder a época do coordenador
  em memória fez os dois gateways retornarem 503. A reinstalação coordenada
  levou 25,06 s a partir do início do procedimento.
- Com um lote local em andamento, outra identidade teve o resultado em
  35 ms e, após a reinstalação, em 15 ms no mesmo ponto de entrada. Os
  contadores confirmaram um único encaminhamento por ensaio. Com a
  correção da fila descrita abaixo, o exercício levou 25 ms para a mesma
  consulta. A cota recusou a identidade ocupada com 429 e a busca
  interativa continuou disponível.
- Com dois coordenadores e um membro etcd, quatro consultas passaram com
  uma única réplica do coordenador e outras quatro após a recomposição.
  Sem etcd, ambos os gateways responderam 503. Após recuperar o volume,
  quatro consultas passaram. O ensaio de 95,48 s inclui a restauração das
  releases em memória e a conferência do primeiro registro de auditoria.
- A CLI verificou sete comandos de leitura, a prévia sem efeito, a transição
  1 → 2 → 1 no pool de lote e o retorno ao modo automático. Uma segunda
  prévia identificou o alvo inválido e a aplicação explícita de `auto`
  removeu a configuração defeituosa.
- As seis verificações de RBAC passaram. O gateway com certificado de
  worker incompatível saiu do Service e respondeu 503. Sob a NetworkPolicy,
  uma nova conexão TCP ao worker foi bloqueada, mas o endpoint continuou
  disponível por 25 s e uma consulta direta respondeu 200. O teste mede
  o resultado de uma consulta e a abertura de um socket separadamente.
  Ele não identifica a conexão interna exata usada pelo SQL.

### Carga pelo Service

A instalação final recebeu 20 consultas interativas e três lotes por
segundo. Os lotes deste perfil usam um join de 512 linhas. Nas três
rodadas de 30 segundos, todas as 2.070 chegadas tiveram resultado correto
dentro do prazo. Os percentis medem do horário programado ao último byte.

| Rodada | Interativas no prazo | p99 interativo | Lotes no prazo | p99 de lote |
| --- | ---: | ---: | ---: | ---: |
| 1 | 600/600 | 15,46 ms | 90/90 | 131,34 ms |
| 2 | 600/600 | 13,44 ms | 90/90 | 119,67 ms |
| 3 | 600/600 | 13,65 ms | 90/90 | 117,30 ms |

A rajada usa 20 clientes interativos, três de lote e dois de exportação,
cada um com identidade própria. Em caso de recusa o cliente faz uma
pausa. O número de tentativas varia entre rodadas de 15 segundos.

Um gateway podia anunciar uma vaga e, após outra admissão ocupar essa vaga,
devolver 503 ao receber o SQL. O destinatário agora verifica a saúde da classe
e usa a fila limitada com o prazo original quando há disputa. O gateway de
origem não repete o SQL. Um teste de regressão força a disputa pela última
vaga e confere o número de execuções.

| Rajada | HTTP 503 antes | HTTP 503 após o ajuste | Consultas válidas após o ajuste |
| --- | ---: | ---: | ---: |
| 1 | 45 | 0 | 1.500 |
| 2 | 15 | 0 | 1.450 |
| 3 | 24 | 0 | 1.482 |

Os [resultados agregados](sql-gateway-operations-results.json) registram
84 recusas em 3.572 tentativas antes da mudança e 4.432 respostas válidas
em 4.432 tentativas depois. A nova imagem foi reinstalada entre os grupos.
As condições de aquecimento, o escalonamento dos Pods e a distribuição
pelo Service podem variar. Estes números descrevem o ensaio local e não
estabelecem uma capacidade máxima ou um ganho de vazão em produção.

### Verificações de integração

Passaram 224 testes Python, sete verificações do chart, Ruff, `go vet` com
e sem Arrow, verificação dos módulos e `govulncheck` com Arrow. A suíte
completa Go com detector de corrida passou nos 20 pacotes com testes,
e sete pacotes passaram sem Arrow. Após a correção final de admissão,
repetimos a seleção de testes de gateway e servidor com detector de
corrida, as verificações estáticas de Go e as medições pelo Service.

## Cuidados antes de ampliar o uso

1. Para manutenção, feche a entrada, confirme os endpoints e aguarde
   filas e reservas zeradas. Aplique a política de rede como controle
   complementar. Para revogação imediata, trate também as conexões abertas.
2. O modo em memória exige troca coordenada se perder a época. No modo
   persistente, simule perda de quórum e restauração com vários membros
   antes de depender do etcd externo. As mutações reescrevem o registro
   completo e precisam de medição na taxa de admissão prevista.
3. Use a prova de saída apenas onde o bloqueio exclusivo do arquivo for
   confiável. Perder o registro ou dois reinícios seguidos podem impedir
   a reconciliação. Nunca libere uma reserva com base no tempo decorrido.
4. Programe a substituição drenada dos Pods após renovar as folhas TLS.
   O perfil `OnDelete` mantém o binário e as credenciais carregadas na
   partida. Confira a versão ativa antes de reabrir tráfego.
5. Ainda falta o [aceite em máquinas independentes](sql-gateway-roadmap.md#o-que-falta-para-fechar-o-gateway-http)
   com dados representativos, armazenamento remoto e custo por classe.
   Dimensione uma reserva mínima para picos mais curtos que a partida de
   um worker. Um cluster sem capacidade para agendar o Pod exige provisão
   de nós separada.
