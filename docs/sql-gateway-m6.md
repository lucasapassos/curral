# M6 do SQL Gateway — roteamento e transporte

**Decisão em 26/12/2026 — manter HTTP/1.1 e rotação por ocupação relativa como padrão.** O gateway permite simular a afinidade e ativá-la explicitamente em pools dedicados. A previsão de custo permanece em simulação. O gRPC foi avaliado em um laboratório separado. Uma consulta continua inteira em um único worker.

## Como interpretar o roteamento

- O modo `off` preserva o seletor original. O modo `shadow` registra quando a preferência mudaria o destino. O modo `affinity` pode desempatar a favor do último worker que terminou uma execução da mesma estrutura com sucesso. Só há mudança se a ocupação relativa empatar, o worker continuar elegível e houver um slot livre. A próxima admissão do pool preserva a vez do worker preterido.
- A chave do [histórico](sql-gateway-contract.md#routing-history) inclui a identidade completa, a revisão que fixa os snapshots e a política, a classe, o banco, o formato, o limite de linhas e a estrutura SQL. Uma chave expira cinco minutos após a primeira conclusão. O processo mantém até 4.096 chaves com 12 observações cada. Os três resultados mais recentes precisam ser consistentes em duração e tamanho. A métrica de duração inclui a transmissão ao cliente e a limpeza da execução.
- O simulador de custo compara medianas de três execuções por instância quando as amostras disponíveis são estáveis. Ele sinaliza um candidato com duração pelo menos 20% menor. O contador representa uma hipótese de escolha. A latência real daquela requisição no outro worker é desconhecida.
- A ativação exige métricas em loopback e a mesma política de pools em todos os processos. Para testar, começar com `--routing-mode shadow` no gateway. O [guia de operação](sql-gateway.md#evaluate-routing-preferences) cobre ativação e retorno ao modo `off`. A recarga do histórico começa do zero a cada reinício.

## Validação do roteamento

O [ensaio de afinidade](../deploy/scale/ROUTING.md) usa um gateway e dois workers de um slot por classe. Cada ensaio cria processos novos sobre o mesmo snapshot local. Com histórico treinado, a consulta alvo recebe parâmetros seletivos antes da medição. Em seguida, o ensaio alterna 512 e 6,4 milhões de pares de entrada, troca a estrutura SQL e termina com uma sequência de 20 consultas iguais por classe. Cada rodada espera as duas respostas e a confirmação das métricas antes de avançar. Essa espera permite conferir a ordem pelos registros de auditoria. A vazão dessa sequência inclui as barreiras entre rodadas.

As [18 combinações de modo, histórico e repetição](sql-gateway-m6-routing.csv) produziram 1.854 consultas. A auditoria associou cada consulta a um único despacho e a uma única execução na classe autorizada. A sequência de destinos em `shadow` coincidiu com a de `off` nas três repetições, tanto a frio quanto após treinamento. Em todas as primeiras buscas treinadas, a afinidade voltou ao worker treinado. As consultas com estrutura inédita começaram sem preferência.

| Modo | Mudanças aplicadas com parâmetros alternados | Escolhas instáveis | Mediana dos p99 com parâmetros alternados | Mediana dos p99 na fase estável |
| --- | ---: | ---: | ---: | ---: |
| off | 0 | sem histórico | 19,27 ms | 5,59 ms |
| shadow | 0 | 83 | 19,99 ms | 5,81 ms |
| affinity | 99 | 87 | 20,58 ms | 5,65 ms |

Cada modo teve 288 consultas com parâmetros alternados e 240 na fase estável. Os p99 da tabela são calculados por classe e por ensaio antes de agregar as medianas. Com parâmetros alternados, o simulador de custo em `shadow` encontrou amostras insuficientes ou inconsistentes em 232/288 decisões. Na fase estável, conseguiu comparar 168/240 e sugeriu troca em 15. Mesmo quando a consulta se repete, uma mudança de parâmetro pode alterar o custo a ponto de invalidar a previsão.

### Chegadas independentes

O [segundo ensaio](../deploy/scale/ROUTING.md#compare-scheduled-arrivals) agenda 40 buscas/s e 8 lotes/s durante quatro segundos, com três repetições e quatro consultas de aquecimento por classe. Cada lote agrega 50 milhões de pares. Cada worker usa uma thread DuckDB, 128 MiB gerenciados e limite de spill de 1 GiB. Os cgroups v2 limitam cada processo de worker a uma CPU, 768 MiB e zero swap. Cliente e gateway compartilham o host com os quatro workers.

Nas três rodadas com [classes isoladas](sql-gateway-m6-isolated.csv) e o seletor padrão, 480/480 buscas e 96/96 lotes cumpriram o prazo. O maior p99 por janela foi de 10,19 ms para buscas e 104,59 ms para lotes. Para a comparação mista mantivemos a exigência da M5 de pelo menos 99% das buscas corretas em 250 ms e 95% dos lotes corretos em 3 s, em cada janela. Para adotar uma opção por padrão, exigimos ainda ganho mensurável sem prejudicar p99, distribuição ou recursos.

As [nove janelas de carga mista](sql-gateway-m6-mixed.csv) concluíram 1.728/1.728 consultas dentro do prazo. Cada modo concluiu 480 buscas e 96 lotes, com metade das consultas de cada classe por worker, sem recusas. As taxas observadas de 39,99 buscas/s e 8 lotes/s acompanharam as chegadas. Este ensaio não determina a taxa de saturação.

| Modo | p95 e p99 das buscas (ms) | p95 e p99 dos lotes (ms) | CPU do gateway por janela (s) | RSS final do gateway (MiB) |
| --- | ---: | ---: | ---: | ---: |
| off | 8,72 / 9,50 | 104,45 / 104,73 | 0,22 | 56,91 |
| shadow | 8,61 / 9,62 | 104,56 / 104,76 | 0,23 | 57,18 |
| affinity | 8,53 / 9,50 | 102,75 / 103,41 | 0,24 | 57,29 |

A tabela mostra as medianas de três janelas por modo. No CSV as duas classes repetem a mesma medição de CPU e memória do gateway. O p99 dos lotes com afinidade caiu 1,32 ms em relação ao padrão, enquanto a mediana de CPU do gateway subiu 0,02 s por janela. Três janelas curtas e armazenamento local compartilhado dão pouca evidência de economia de I/O. Manter a afinidade opcional e exigir uma comparação de leituras remotas e caudas de latência antes de promovê-la.

### Interrupção e drenagem

Repetimos a [queda de processo durante um stream](../deploy/scale/HORIZONTAL.md#fault-evidence) com `--routing-mode affinity`. A primeira consulta nova terminou no sobrevivente em 1,670 s e no substituto em 3,983 s a partir da queda. A auditoria confirmou que o SQL interrompido teve um único despacho. A reserva incerta permaneceu ocupada. Na redução do pool, as 100.000 linhas do segundo stream chegaram antes do encerramento do worker. Esse teste funcional coincidiu com a regressão e seus tempos servem apenas como registro dessa execução.

## HTTP e gRPC

O [laboratório de transporte](../tools/transport/README.md) transmite 262.144 linhas sintéticas já codificadas como Arrow IPC ou NDJSON. Cada cenário usa mTLS no loopback, blocos de até 32 KiB, limite de 32 MiB e uma transferência de aquecimento. O cliente lento espera 1 ms a cada 64 KiB. Cada combinação foi medida em três processos independentes com duas CPUs lógicas disponíveis ao runtime Go. O gRPC confirma o início da tentativa antes do envio do pedido para impedir repetição automática, ao custo de uma ida e volta adicional.

As [24 transferências medidas](sql-gateway-m6-transport.csv) preservaram o mesmo SHA-256 dentro de cada formato. A carga útil foi de 12.111.648 bytes em Arrow e 21.853.399 bytes em NDJSON. Cada célula abaixo é a mediana de três medições.

| Formato | Leitor | Transporte | Primeiro byte (ms) | Último byte (ms) | MiB/s | CPU (ms) | RSS final (MiB) |
| --- | --- | --- | ---: | ---: | ---: | ---: | ---: |
| Arrow IPC | rápido | HTTP | 0,14 | 5,16 | 2.232,87 | 8,15 | 71,05 |
| Arrow IPC | rápido | gRPC | 0,19 | 28,85 | 400,17 | 51,89 | 82,77 |
| Arrow IPC | lento | HTTP | 0,42 | 222,47 | 51,90 | 37,36 | 71,29 |
| Arrow IPC | lento | gRPC | 1,07 | 273,63 | 42,21 | 134,61 | 82,56 |
| NDJSON | rápido | HTTP | 0,14 | 9,30 | 2.234,13 | 14,57 | 72,78 |
| NDJSON | rápido | gRPC | 0,28 | 29,49 | 706,45 | 49,70 | 92,33 |
| NDJSON | lento | HTTP | 0,32 | 406,20 | 51,30 | 67,66 | 72,54 |
| NDJSON | lento | gRPC | 0,63 | 484,48 | 43,02 | 214,06 | 91,57 |

HTTP consumiu menos CPU e completou a transferência antes em todas as combinações de formato e leitor. Com leitor lento, o ritmo de consumo dominou o tempo total. A versão do protótipo gRPC usa mensagens Protobuf e janelas de transporte fixas. Os números descrevem estas implementações em loopback.

O laboratório mede o processo que contém as duas pontas da transferência, incluindo a conferência do conteúdo. O tempo de CPU e a memória combinam cliente e servidor. O pico de memória inclui o preparo dos dados e o aquecimento. A vazão considera bytes úteis. O ensaio exclui DuckDB, autorização, filas, auditoria, o cliente público e a rede entre máquinas. Não há opção de gRPC na CLI do cluster. Para repetir a comparação, usar os comandos do laboratório.

## Qualidade, segurança e limites

Base `880b504e6569` com alterações locais M1–M6. Linux amd64, Intel Core Ultra 7 268V com oito núcleos, Go 1.27.5 e DuckDB 2.0.1. O binário Arrow medido tem SHA-256 `b4bd37aa6234882491dd5c738f870ec0ed28bebe0ff896af13e94b7000f19c5d`. O SHA-256 da lista ordenada de hashes dos 102 arquivos novos ou modificados com extensões go, mod, rego, py, yaml e txt é `3a333a1c8405023c82db26459403cfc9193c3d802bb8e524327811e3a59a4892`.

- A revisão independente identificou preferências que podiam sobreviver à validade da sondagem ou a mudanças no histórico durante a espera. A validação no instante da reserva agora descarta a preferência após expiração, substituição, alteração da janela ou remoção do histórico. Há cobertura com relógio virtual e testes de concorrência.
- A revisão também levou à verificação de término da escrita no servidor após cancelamento, à fase de custo estável e à conferência de uma decisão de custo para cada despacho elegível. Os testes de transporte cobrem mTLS, equivalência dos resultados, cancelamento sob contrapressão, limite de tamanho e interrupção de stream.
- A regressão `go test -race -count=1 -tags duckdb_arrow ./...` passou nos 18 pacotes com testes, incluindo carga mista, cliente Python e spill com a extensão local. Após a revisão, repetimos com detector de corridas os cenários afetados de CLI, servidor, escalonador e transporte. Também passou a variante do agente com Arrow e detector de corridas.
- Passaram os builds padrão, Arrow e Arrow com agente, `go vet` nas quatro combinações de tags e `go mod verify`. O `govulncheck -tags duckdb_arrow ./...` não apontou vulnerabilidades conhecidas. Passaram os 28 testes Python e os testes sem Arrow nos pacotes afetados.
- A [M5](sql-gateway-m5.md) ainda exige validação em máquinas independentes. O cache de páginas do host é compartilhado. O ensaio mede o histórico frio ou treinado do roteador, sem esvaziar o cache do sistema operacional. Não há medição de I/O remoto, custo de R2, memória ou spill por consulta.
- A entrega direta e a exportação assíncrona continuam condicionadas a evidências de que a transferência domina a execução real. O [piloto de trabalhos particionados](sql-gateway-roadmap.md#m7-e-m8--trabalhos-em-vários-nós) depende de um trabalho que exceda a capacidade de um único nó e de um snapshot comum.
