# M7 do SQL Gateway — piloto de agregações particionadas

**Decisão em 26/12/2026 — manter a execução opcional.** O piloto somou
valores e contou linhas com exatidão. O tempo de execução dependeu da
disposição física dos dados. A consulta inteira coube em um único worker
nos dois arranjos. Para escolher um caminho de execução, comparar primeiro
com o DuckDB local usando o mesmo número total de threads.

O [guia de operação](sql-gateway.md#partition-jobs) mostra como ativar
`--partition-jobs` e chamar `POST /v1/jobs`. A rota recebe apenas o nome
de um cálculo definido pelo operador. O comportamento de `/v1/query`,
do standalone e do roteamento da [M6](sql-gateway-m6.md) permanece igual.

## O que foi validado

- A chave nula pertence à primeira faixa. Um valor nulo participa apenas da
  contagem de linhas. Uma faixa vazia contribui com zero linhas e soma nula.
  A soma final é nula se a contagem de valores for zero.
- As entradas são inteiros com sinal até 64 bits. O DuckDB calcula a soma
  em `HUGEINT`. O redutor verifica cada subtotal contra os extremos de
  `BIGINT` multiplicados pela contagem de valores. A contagem total cabe
  em 63 bits positivos, portanto a soma cabe em 128 bits com sinal.
  A resposta usa strings decimais para preservar a precisão em clientes JSON.
- Cada fragmento exige autorização como consulta, uma vaga de lote, cotas
  e a revisão fixada do cluster. O worker reconstrói o SQL a partir do
  plano, verifica a tabela física e compara a política com a da agregação
  sem cortes. O gateway exige a mesma decisão de limites, filtros e máscaras
  nos fragmentos. Os testes incluem uma máscara que mudava com o texto SQL.
- O teste da CLI usou delegação, restrição por linha e máscara nula. Um
  usuário viu sete linhas, cinco valores e soma `18446744073709551625`.
  Outro viu quatro linhas, zero valores e soma nula. Ambos coincidiram com
  a consulta individual. Uma credencial interativa recebeu 403 na rota de
  trabalhos e continuou autorizada a consultar o worker interativo.
- A falha de uma partição cancela as demais. O gateway descarta o resultado
  em caso de perda, repetição, troca de índice, revisão ou identidade
  divergente, resposta truncada ou expiração. Uma reserva incerta continua
  sujeita à reconciliação do cluster. O cliente recebe somente a resposta
  final e não há repetição automática de trabalho.

## Ensaio local

Cliente, gateway e três workers no mesmo host Linux amd64, Intel Core Ultra
7 268V de oito núcleos e 30 GiB de RAM. HTTP no loopback e mTLS interno.
Um worker interativo e dois de lote, uma vaga por processo, 128 MiB de
memória gerida pelo DuckDB e 1 GiB de temporários por worker. A configuração
de duas threads vale para cada worker. O trabalho de duas partições pode
usar o dobro das threads e da memória de uma consulta individual.

O [ensaio reproduzível](../deploy/scale/PARTITION.md) alterna a ordem de três
pares de execuções após aquecimento. Cada par usa a mesma identidade,
política e cópia imutável de 50 milhões de linhas. Em cada inicialização
o script recria o arquivo, as chaves e os certificados. O [CSV](sql-gateway-m7-results.csv)
registra revisões, hashes, identificadores, fila máxima, latência e distribuição.
Cada consulta individual usou um worker. Cada trabalho medido teve um
despacho em cada um dos dois workers de lote. O Python conferiu os três
campos do resultado com aritmética inteira independente.

| Linhas | Valores não nulos | Soma exata |
| ---: | ---: | ---: |
| 50.000.000 | 37.500.000 | 57646075230342348743750000 |

O corte foi zero. Em `interleaved`, uma chave a cada 101 linhas é nula.
Em `grouped`, as linhas com chave nula vêm primeiro e as demais seguem
ordenadas pela chave. A primeira partição inclui todas as chaves nulas e
negativas. Os dois arranjos contêm os mesmos pares de chave e valor.
Espalhar os nulos pode obrigar a primeira partição a visitar mais blocos.
A consulta simples também pode dispensar a leitura da chave. O ensaio
mede tempo de ponta a ponta. Não mede diretamente blocos lidos.

### Metas e comparação

Na referência interativa isolada, três janelas de três segundos com 20
chegadas/s concluíram 180/180 buscas em até 100 ms. O maior p99 foi
36,17 ms. Na referência de lote isolada por classe, as 12 execuções
terminaram em até 625 ms. Fixamos para a carga mista pelo menos 99% das
buscas corretas em 100 ms por janela e todos os lotes corretos em até 3 s.
O gerador conta todas as chegadas programadas durante cada lote. A duração
das janelas e o número de amostras variam com o tempo do lote.

As primeiras séries coincidiram com a regressão. Com uma thread por worker
e 20 buscas/s, a mediana em `mixed` passou de 268,10 para 469,73 ms com
nulos espalhados e de 248,91 para 169,36 ms com nulos agrupados. A repetição
`repeat` manteve a direção do efeito. A série `two` usou duas threads por
worker. As três séries concluíram 178/178 buscas dentro da meta.

### Comparação final sem a regressão em segundo plano

Repetimos as medições após encerrar os testes. Cada célula mostra a
mediana de três execuções em milissegundos. As colunas centrais usam o
mesmo orçamento nominal de duas threads DuckDB. A série `clean` usa uma
thread por worker e a série `clean2` usa duas.

| Chaves nulas | 1 worker × 1 thread | 1 worker × 2 threads | 2 workers × 1 thread | 2 workers × 2 threads |
| --- | ---: | ---: | ---: | ---: |
| Espalhadas | 150,93 | 83,94 | 255,43 | 145,45 |
| Agrupadas | 152,16 | 82,74 | 107,66 | 65,50 |

**Com duas threads no total, um worker foi mais rápido nos dois casos.**
Dividir o trabalho aumentou a mediana em 30,1% com nulos agrupados e em
204,3% com nulos espalhados. Se a comparação partir de um único worker
de uma thread, acrescentar outro reduziu a mediana em 29,2% com nulos
agrupados e a aumentou em 69,2% com nulos espalhados. O resultado mais
rápido com nulos agrupados usou quatro threads. Não medimos um worker de
quatro threads.

As 77 buscas programadas na rodada final terminaram em até 100 ms.
O maior p99 observado por janela foi de 8,64 ms. As janelas curtas limitam
a interpretação da cauda. Contando as séries mistas anteriores, foram
255/255 buscas dentro do prazo. Os 72 lotes registrados no CSV devolveram
o resultado exato em até 625 ms, com espera máxima de 0,651 ms na fila
por despacho. As três janelas interativas isoladas ficam fora desses totais.

### Falhas e auditoria

Em três execuções do [teste de perda de worker](../deploy/scale/partition_fault.py),
o primeiro fragmento terminou com 200. Depois de confirmar que o segundo
ainda ocupava uma vaga, o teste encerrou o respectivo processo descartável.
O gateway registrou dois despachos e um trabalho com 503, sem nenhum campo
de agregação na resposta. A consulta interativa seguinte terminou com 200
nas três execuções. O teste de desconexão verificou os pedidos de
cancelamento dos dois identificadores em voo.

## Revisão e qualidade

Base `880b504e6569` com alterações locais M1–M7. Go 1.27.5 e DuckDB 2.0.1.
SHA-256 do binário Arrow `a25eea6974f2859fac4f9c637f1800084c2459b8ccbd8ce2fb1edf89dae020c7`.
SHA-256 da lista ordenada de hashes dos 117 arquivos novos ou modificados
com extensões go, mod, rego, py, yaml, yml e txt
`d9a3d616549438ed4835635f9ea379d34d256fab40f7039906b48c68dc2d20e8`.

- A primeira integração recebeu 429 antes da recusa de política esperada
  para uma chave com cota de uma execução. O gateway agora reduz o
  paralelismo inicial conforme a capacidade e as cotas conhecidas.
  Cada fragmento passa pela admissão real mesmo após esse ajuste.
- A revisão independente levou à recusa de views e colunas geradas,
  à comparação das proteções e ao vínculo entre os eventos dos workers
  e do gateway. A segunda revisão identificou o risco de renovar o prazo
  por partição. Agora o prazo da política começa na chegada ao gateway
  e vale para todas as ondas. O revisor confirmou as correções.
- Após as correções, `go test -race -count=1 -tags duckdb_arrow ./...`
  passou nos 19 pacotes com testes. A execução incluiu a carga mista,
  o cliente Python e o teste de spill com a extensão local.
- Passaram três repetições integradas dos testes da M7, os testes sem Arrow
  dos pacotes afetados, os testes com agente e detector de corridas, os
  34 testes Python e os builds padrão, Arrow e Arrow com agente.
  `go vet` passou nas quatro combinações de tags. `go mod verify` passou e
  `govulncheck -tags duckdb_arrow ./...` não apontou vulnerabilidades conhecidas.

## Critério para avançar

O cache de páginas, CPU e disco são compartilhados. Os ensaios locais
não demonstram escala entre máquinas, custo de armazenamento remoto ou
saturação de um nó. O ganho em um arranjo físico não autoriza ativação
automática. Para reabrir a [decisão da M8](sql-gateway-m8.md),
selecionar um lote real que exceda um limite medido em um worker, registrar
o custo de replicar o snapshot e comparar com mais threads no mesmo nó.
A homologação multinó da [M5](sql-gateway-m5.md) continua pendente.
