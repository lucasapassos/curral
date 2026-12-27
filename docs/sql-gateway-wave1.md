# Gateway SQL · Onda 1

**Decisão local.** Para a carga sintética testada, dois workers compartilhados
reduziram o pior p99 interativo de 135,2 para 10,3 ms em relação a um worker.
Com quatro, o pico de RSS subiu de 251,4 para 443,5 MiB e a vazão se manteve
perto das 23 consultas/s oferecidas. No Kubernetes, se a continuidade durante
a perda de um nó for necessária, planeje a separação dos dois grupos de
gateway e workers desde a instalação.

Os [resultados agregados](sql-gateway-wave1-results.json) seguem o
[roteiro de reprodução](../deploy/lab/README.md#onda-1--resiliência-e-capacidade).
O ensaio usou um host Linux com processos locais e clusters kind descartáveis.
A [validação em máquinas independentes](sql-gateway-roadmap.md) continua
pendente. A escala automática dos workers fica restrita ao Kubernetes.
Em Docker e em instalações avulsas a [expansão é manual](../deploy/cluster/MANUAL.md).

## M28 · Falhas e recuperação

| Falha induzida | Evidência | Consequência operacional |
|---|---|---|
| Dois workers de lote interrompidos durante exportações | Duas respostas truncadas, duas liberações automáticas e duas novas consultas com 200. | Só retome a cota depois de confirmar o término da execução anterior. Descarte respostas parciais. |
| Gateway interrompido durante exportação | O outro gateway respondeu 200 à interativa. A leitura da exportação pelo port-forward expirou. A identidade do lote continuou recebendo 429 após a saída do worker. | O laboratório comprovou a saída dos contêineres, drenou o ambiente e reinstalou o perfil em memória com nova época. Quatro consultas passaram e a auditoria foi preservada. |
| Bloqueio de rede entre gateway e worker | A política bloqueou TCP novo. Uma conexão estabelecida ainda respondeu 200. Reiniciado sob bloqueio, o gateway respondeu 503 e saiu do Service. O par respondeu 200. | Teste conexões existentes e novas. Confira os endpoints antes de considerar a falha isolada. |
| Perda de quórum de três membros etcd com dois coordenadores | Houve reeleição. Com um membro vivo, ambos devolveram 503 na prontidão e na aquisição. Após recuperação a época e a reserva persistiram, e uma liberação obsoleta recebeu 409. | Planeje a disponibilidade do coordenador separadamente. Este ensaio usou etcd local com mTLS. |
| Limites de memória e temporários do DuckDB | Cada limite gerou um erro controlado e o respectivo worker respondeu à consulta seguinte. | O ensaio exercitou os limites do motor. Disco cheio no host e encerramento pelo kernel continuam fora da cobertura. |

O procedimento de reinstalação é exclusivo do laboratório fechado. Para
reservas persistidas, consulte o [guia de coordenação](sql-gateway-coordination.md).
Reiniciar um gateway por si só é insuficiente para provar o fim de uma consulta.

### Efeito da distribuição de Pods

Pausamos um nó de execução sem o coordenador, verificamos os endpoints do
Service e retomamos o nó. O cenário priorizou preservar um grupo completo
quando a distribuição permitia.

| Instalação | Nós de execução | Detecção | Retirada confirmada | Endpoints sobreviventes | Recuperação |
|---|---:|---:|---:|---:|---:|
| Padrão | 3 | 47,7 s | 47,7 s | 0 de 2 | 13,1 s |
| Grupos isolados | 4 | 52,2 s | 52,3 s | 1 de 2 | 13,3 s |

Na primeira instalação o nó afetou os dois grupos. Na segunda, o sobrevivente
atendeu uma consulta interativa e um lote via port-forward. A retirada foi
verificada após detectar a perda de prontidão do nó. Esses tempos indicam
quando o teste confirmou o estado e não medem a duração da indisponibilidade.
A recuperação conta da retomada do nó até validar gateways e auditoria.

Em uma instalação nova com dois gateways, habilite
[`gateway.isolateShards=true`](../charts/curral/README.md#optional-shard-isolation)
para impedir que Pods de grupos distintos dividam um nó. O padrão continua
desativado. Reserve ao menos quatro nós elegíveis para dois workers por
classe e grupo. PVCs já vinculados podem impedir o agendamento. O ensaio
manteve os volumes no nó original e não simulou perda de host físico.

## M29 · Carga programada

Cada configuração recebeu três rodadas de cinco segundos, 20 interativas/s
e três lotes/s, com 20 e três identidades respectivamente. São 300 interativas
e 45 lotes por configuração. As 3.450 consultas das dez configurações
foram validadas dentro dos prazos. A meta por rodada exige 99% das interativas
corretas em 250 ms e 95% dos lotes corretos em 3 s, desde a chegada programada.
Recusas e atrasos entram no denominador. Os percentis consideram respostas
válidas. O JSON registra o maior p50, p95 e p99 entre as rodadas por classe.
Com 15 lotes por rodada, o p99 de lote reflete o extremo da amostra.

### Processos estáticos em loopback

| Configuração | Válidas | p99 interativa / lote (ms) | CPU (s/1.000 válidas) | Pico RSS (MiB) | Consultas por executor |
|---|---:|---:|---:|---:|---|
| Servidor único | 345 | 10,5 / 123,6 | 16,87 | 101,6 | 345 |
| Gateway + 1 worker | 345 | 135,2 / 163,1 | 18,90 | 156,7 | 345 |
| Gateway + 2 workers | 345 | 10,3 / 108,6 | 18,00 | 251,4 | 172 / 173 |
| Gateway + 4 workers | 345 | 15,4 / 119,8 | 18,09 | 443,5 | 87 / 87 / 87 / 84 |

O servidor único usou `curral serve` via HTTP com duas threads e duas vagas.
Cada worker tinha uma thread e uma vaga. A ordem das configurações variou
entre rodadas. CPU e RSS vêm de `/proc` e incluem o gateway quando presente.
Todos os cenários atingiram a meta. A distribuição equilibrada comprova
o uso dos workers. Para medir vazão máxima seria preciso aumentar a taxa
até atingir saturação. Cada consulta SQL continua em um único worker.

### Pools dedicados no Kubernetes

Os perfis usaram o Service com TLS e um cliente efêmero no cluster.
Cada gateway precisa de pelo menos um worker por classe. Um gateway
permitiu de dois a quatro workers. Com dois gateways, a faixa foi de
quatro a oito. Os perfis fixos diferem pela permissão de encaminhar para
o par. Os três últimos usam encaminhamento e variam a política de escala.

| Perfil | Gateways | Workers mín.–máx. | Pico observado | p99 interativa / lote (ms) | CPU (s/1.000 válidas) | Memória (MiB) | Vagas ociosas |
|---|---:|---:|---:|---:|---:|---:|---:|
| Reativo | 1 | 2–4 | 3 | 30,9 / 301,1 | 19,61 | 115,8 | 75,8% |
| Fixo | 2 | 4 | 4 | 14,5 / 150,8 | 18,82 | 173,3 | 90,5% |
| Fixo com encaminhamento | 2 | 4 | 4 | 27,8 / 205,6 | 18,47 | 170,4 | 89,3% |
| Reativo | 2 | 4–8 | 5 | 19,9 / 164,7 | 21,47 | 175,2 | 90,7% |
| Reserva fixa | 2 | 8 | 8 | 14,1 / 118,2 | 16,30 | 257,2 | 95,8% |
| Preditivo | 2 | 4–8 | 5 | 19,1 / 117,4 | 18,67 | 170,5 | 90,8% |

A ociosidade é a fração de vagas sem consulta ativa nas amostras da carga.
Picos breves podem escapar. CPU e memória vêm do kubelet e somam gateway,
operador, coordenador e workers. A janela de recursos inclui a preparação e
a remoção dos clientes entre as rodadas, mas exclui seus próprios recursos.
A memória é o pico observado do conjunto de trabalho dos Pods. Cada Pod
precisa de duas amostras para contribuir para o delta de CPU. Compare custos
dentro de cada tabela, pois o RSS de processos e os dados do kubelet têm
coberturas diferentes.

No perfil de um gateway, o operador detectou demanda por lote e registrou
a vaga extra pronta em 1,026 s. O segundo worker processou 8 de 45 lotes.
Após a verificação de inatividade e a leitura das auditorias, a espera
restante para retornar ao mínimo foi de 33,1 s. O modo fixo sem
encaminhamento dividiu as interativas em 146 e 154 e os lotes em 22 e 23.
Com encaminhamento habilitado na mesma capacidade, nenhuma chegada dessa
série encontrou todas as vagas locais ocupadas. A diferença de p99 entre os
dois perfis não permite atribuir um custo ao encaminhamento.

No modo reativo com dois gateways, a vaga adicional levou 2,066 s para
ficar pronta segundo o operador e recebeu só 1 dos 45 lotes. As 300
interativas dividiram-se igualmente entre os dois grupos. A espera restante
para voltar a quatro workers foi de 37,3 s. Em rajadas curtas, acompanhe
as consultas efetivamente atendidas por cada réplica antes de ampliar a
reserva. O kubelet amostrou sete Pods nesse perfil, embora a auditoria
tenha registrado trabalho no quinto worker. A contribuição da réplica
breve pode, assim, ficar de fora do custo estimado.

Com oito workers prontos, cada worker interativo executou 75 consultas.
Mesmo com todos os executores utilizados, 95,8% das vagas amostradas
ficaram ociosas. Para esta taxa, mantenha o mínimo de um worker por classe
em cada gateway como ponto de partida. Reavalie com o padrão de rajadas
e os prazos reais antes de aumentar o mínimo.

O perfil preditivo registrou expansão por demanda presente (`demand`).
Três janelas curtas não demonstram antecipação. Um ensaio de previsão
precisa de rajadas recorrentes, históricos comparáveis e verificação da
causa de cada decisão no operador.

### Expansão e encaminhamento sob saturação

Mantivemos um lote longo ativo em um gateway e verificamos dois caminhos
separadamente após a restauração do perfil padrão.

- Em `lab-smoke`, o pool passou de um para dois workers de lote. Entre
  enviar o primeiro lote e confirmar a segunda consulta com sucesso
  passaram 3,660 s. O gateway voltou a anunciar uma vaga 32,747 s após
  o fim do lote original. Conferimos a remoção do Pod e a volta do
  StatefulSet a uma réplica.
- Em `lab-peer`, o outro gateway aceitou exatamente uma consulta de lote,
  concluída em 13 ms enquanto o primeiro lote ainda estava ativo. A
  interativa respondeu 200 e a tentativa simultânea com a identidade
  ocupada recebeu 429. Essa medição inclui o transporte via port-forward.

Os dois ensaios validam caminhos funcionais. Uma única observação de tempo
por cenário não estabelece um prazo garantido de recuperação ou expansão.

## Verificações da entrega

Passaram as suítes Go com e sem `duckdb_arrow` em 20 pacotes com testes
por configuração, 246 testes Python e oito verificações do chart.
Também passaram `go vet` nos dois modos, `go mod verify`, formatação Go,
Ruff e lint do Helm. O ensaio de partição conferiu que cada conta do
operador só pôde alterar a escala do próprio pool de lote e não conseguiu
ler Secrets. Os relatórios agregados foram conferidos contra as contagens
de consultas e os totais por executor.
