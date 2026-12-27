# M8 do SQL Gateway — decidir quando distribuir uma consulta

**Decisão local em 26/12/2026.** Manter cada `/v1/query` em um worker DuckDB.
Escalar os pools para atender mais consultas independentes. Reservar
`/v1/jobs` para as contagens e somas inteiras cadastradas pelo operador na
[M7](sql-gateway-m7.md). Adiar o investimento em outro executor até que
um lote real ultrapasse um limite medido do nó e justifique o custo da troca
de dados. A M8 acrescenta uma referência de execução e critérios de aceite.
As rotas, políticas de produção e regras de repetição permanecem iguais.

O [ensaio posterior com nós isolados](sql-gateway-isolated.md) compara
capacidade horizontal e vertical e mede o efeito de limites de memória e
temporários sobre a mesma consulta.

Há dois resultados anteriores relevantes para a escolha.

- Na [M5](sql-gateway-m5.md), sob 90 buscas e 14 lotes por segundo, passar de
  dois para seis workers locais elevou a quantidade de lotes no prazo de
  57/168 para 168/168. As 1.080 buscas cumpriram o prazo em cada configuração.
- Na [M7](sql-gateway-m7.md), com duas threads no total e 50 milhões de
  linhas, o DuckDB local levou 82,74 ms contra 107,66 ms do trabalho em dois
  workers com chaves nulas agrupadas. Com as chaves intercaladas foram
  83,94 e 255,43 ms. Dividir a consulta pode repetir leituras.

## Referência local

Um gateway em loopback, três workers com mTLS e uma vaga por processo.
Um worker exclusivo para consultas interativas e dois elegíveis para lotes.
Um lote por vez, enviado por `batch-a`, com 1, 2 ou 4 threads configuradas
por worker. Cada worker tem limite DuckDB de 1 GiB e 1 GiB para temporários.
Um único host Linux amd64, Core Ultra 7 268V com oito CPUs lógicas e 30 GiB
de RAM. O arquivo somente leitura, a CPU e o cache de páginas são comuns.
Não há isolamento físico nem medição do pico de memória.

As [consultas](../deploy/scale/m8_queries.py) usam 4 milhões de pedidos e
1 milhão de clientes. Um em cada 64 valores é nulo e há clientes repetidos nas duas
metades dos pedidos. A resposta de cada consulta é um inteiro, para separar
o custo do cálculo do custo de entregar muitas linhas. Fórmulas em Python
calculam o resultado exato. [Testes com SQLite](../deploy/scale/test_m8_queries.py)
usam dados gerados de forma independente e tamanhos com restos diferentes.
A auditoria compara identidade, classe, worker, instância, revisão e hash
do SQL entre gateway e worker e exige uma única execução bem-sucedida.

### Metas e método

Três repetições por cenário, invertendo a ordem dos lotes na segunda.
Na referência isolada cada janela interativa durou dois segundos com 20
chegadas/s. Das 360 buscas, todas terminaram em até 100 ms e o maior p99
por janela foi 10,685 ms. O lote mais lento levou 457,471 ms. Após essa
referência, fixamos os critérios locais para a carga mista.

- Pelo menos 99% das chegadas por janela precisam retornar o valor correto
  em até 100 ms desde o instante programado, incluindo recusas e descartes
  no denominador. O programa também exige zero respostas inválidas.
- Todos os lotes devem retornar o inteiro correto em até 500 ms cada,
  arredondando o maior tempo isolado para o próximo múltiplo de 100 ms.
  Conferir o prazo em `wall_ms` do CSV. A proteção de execução do worker
  continua em 45 s. Esses objetivos são locais e exploratórios.

Na fase mista a primeira busca é agendada no início de cada lote e as
seguintes a cada 50 ms até o lote terminar. O relógio reinicia a cada lote.
Isso dá peso maior aos lotes curtos do que uma carga contínua de 20 buscas/s.
As janelas têm menos de 100 chegadas e o p99 de cada uma é o máximo.
A busca curta lê uma única linha pelo ID. O experimento mede interferência
com um lote ativo e capacidade livre no segundo worker de lote.

### Resultados observados

Medianas de três execuções em milissegundos, do envio à validação do último
byte pelo cliente. Cada célula mostra **isolado / com buscas interativas**.
O [CSV com as 81 janelas](sql-gateway-m8-results.csv) contém também tempos
de fila, chegadas, resultados, worker, ID do lote, snapshot e revisão.

| Operação | Inteiro esperado e obtido | 1 thread | 2 threads | 4 threads |
| --- | ---: | ---: | ---: | ---: |
| Junção e soma ponderada | 63001428000000 | 39,04 / 47,20 | 33,59 / 27,62 | 39,17 / 28,49 |
| Ordenação e posição central | 33 | 150,17 / 139,93 | 96,05 / 86,81 | 64,09 / 59,08 |
| Soma de prefixos por janela | 15749983000000 | 444,64 / 438,99 | 235,15 / 240,56 | 146,92 / 141,80 |
| Clientes distintos | 999999 | 69,32 / 69,16 | 61,65 / 66,42 | 33,96 / 34,26 |

Todos os 72 lotes deram o resultado esperado. Na carga mista, os 36 lotes
cumpriram o prazo, com 18 por worker e máximo de 456,723 ms. As 97 buscas
agendadas terminaram no prazo, com máximo de 8,431 ms. A maior espera de
admissão na carga mista foi 0,007 ms para lotes e 0,016 ms para buscas.
Não houve recusas, timeouts ou descartes.

A janela foi a operação mais demorada. Em carga mista, passar de uma
para quatro threads no mesmo worker reduziu a mediana em cerca de 68%.
Na junção, duas threads tiveram a menor mediana nas duas fases. As três
repetições não permitem afirmar que pequenas diferenças sejam estáveis
ou atribuir uma queda de tempo à presença de buscas. Cada snapshot ocupou
4.730.880 bytes. A alta compressibilidade do dado sintético, a baixa
concorrência e a duração curta limitam a extrapolação para produção.

## O que cada operação exigiria

| Operação | Plano possível entre workers | Condição de equivalência e risco |
| --- | --- | --- |
| Junção por cliente | Replicar a dimensão pequena ou redistribuir ambos os lados pela mesma chave. | Preservar a multiplicidade, tratar as chaves nulas segundo a comparação e limitar memória por réplica. Uma chave muito frequente pode concentrar trabalho. |
| Redistribuição | Projetar só as colunas autorizadas, particionar com tipos e funções de hash compatíveis e limitar buffers por destino. | Detectar perda, duplicação e mistura de snapshots. Medir a maior partição e o consumidor mais lento. |
| Ordenação | Separar intervalos por amostragem, ordenar localmente e combinar na ordem das faixas. | O teste seleciona o ID na posição central com nulos no fim e ID como desempate. Um piloto precisa conferir a sequência completa e os limites entre faixas. |
| Janela | Reunir cada grupo de `id % 16` e ordenar por ID dentro do grupo. | A soma dos prefixos exercita o quadro `ROWS`. Comparar também cada prefixo. Uma janela sem partição pode concentrar o estado em um nó. |
| Distintos | Eliminar duplicatas locais, redistribuir chaves e deduplicar novamente antes da contagem. | Descartar nulos e contar uma só vez cada chave presente em vários nós. Somar contagens locais superestima o resultado. |
| Recuperação | Persistir saídas verificáveis por etapa e confirmar uma tentativa por partição. | Reexecutar apenas etapas determinísticas com entradas fixas, dentro do prazo original. Abortar se houver dúvida sobre a tentativa vencedora ou se a resposta já começou. |

Os escalares servem de referência para estas quatro consultas. Uma futura
comparação entre motores também precisa cobrir tipos, overflow, collation,
fusos horários, empates, conjuntos vazios e resultados com várias linhas.

## Orçamento da troca de dados

Estimativa em MB decimais. Os pedidos têm três campos de oito bytes e os
clientes têm dois. São 112 MB lógicos antes da projeção. Para dois nós,
assumir distribuição inicial uniforme, independente do destino, sem cópia
local da outra metade, compressão, enquadramento, filtragem ou redução prévia.
Redistribuir por hash ou faixa move em média `entrada × (1 − 1/p)` bytes
entre `p` nós. Replicar uma dimensão inicialmente dividida envia
`dimensão × (p − 1)`. Para tráfego agregado `B` em bytes e banda útil
agregada `R` em bits/s, o tempo ideal ocupado no enlace é `8B/R`.

| Estratégia hipotética | Entrada projetada | Tráfego entre dois nós | A 1 Gbit/s | A 10 Gbit/s |
| --- | ---: | ---: | ---: | ---: |
| Junção com redistribuição de ambos os lados | 64 + 16 MB | 40 MB | 320 ms | 32 ms |
| Junção com réplica dos clientes | 16 MB replicáveis | 16 MB | 128 ms | 12,8 ms |
| Ordenação por faixa | 64 MB | 32 MB | 256 ms | 25,6 ms |
| Janela por grupo | 64 MB | 32 MB | 256 ms | 25,6 ms |
| Distintos sem redução local | 32 MB | 16 MB | 128 ms | 12,8 ms |

Esses tempos modelam somente o envio dos dados indicados. Transferências
podem se sobrepor ao processamento. Medir também leitura, serialização,
barreiras, ordenação final, spill, retransmissões e gravação e leitura de
intermediários para recuperação. A transferência final de uma ordenação
completa pode exceder a da consulta escalar. Com réplicas integrais como na
M7, a dimensão pode estar disponível em cada nó. Nesse caso contabilizar a
distribuição do snapshot e sua verificação no início de cada processo.

Calcular o custo por lote dentro do prazo dividindo o custo total da janela
pelo número de lotes válidos no prazo. Incluir horas dos gateways e workers
ociosos ou ocupados, armazenamento, tráfego tarifado, requisições, manutenção,
tentativas perdidas e cópias por revisão, inclusive em substituições. Sem
lotes no prazo o cenário falha. Não há tarifas nem medições de rede entre
hosts disponíveis para atribuir um valor monetário.

## Alternativas e condição para avançar

| Caminho | Benefício | Custo operacional e decisão |
| --- | --- | --- |
| DuckDB por worker | Sem troca de linhas entre workers. Preserva a autorização e o dialeto atuais. | Medir threads, memória, disposição dos dados e spill por lote. Manter como padrão enquanto atende aos objetivos. |
| Integrar um executor existente | O [Trino](https://trino.io/docs/current/overview/concepts.html) já coordena etapas, tarefas e troca de dados. | Operar outro cluster, catálogo, política, observabilidade e armazenamento de intermediários. Primeira alternativa a prototipar se o limite real for confirmado. |
| Construir um executor com DuckDB | Controlar o subconjunto SQL e manter o cálculo local de cada fragmento. | Desenvolver e manter planejamento, particionamento, fluxo entre nós, recuperação, autorização e compatibilidade. Reavaliar apenas se a integração falhar em requisitos essenciais e houver orçamento. |

O [conector DuckDB do Trino](https://trino.io/docs/current/connector/duckdb.html)
exige o mesmo caminho para o mesmo armazenamento em todos os nós.
É preciso demonstrar que o plano da fonte escolhida paraleliza a leitura.
A [recuperação por tarefa](https://trino.io/docs/current/admin/fault-tolerant-execution.html)
depende de suporte do conector e da configuração de troca. Os
[filtros e máscaras via OPA](https://trino.io/docs/current/security/opa-access-control.html)
exigem configuração própria. Nenhuma equivalência de política foi demonstrada.
Esta avaliação do Trino é documental.

1. Registrar uma consulta real anonimizada, distribuição de chaves, snapshot,
   custo, prazo e limite excedido de forma repetível após ajustar o nó local.
   Concluir a homologação em máquinas independentes da [M5](sql-gateway-m5.md).
2. Exigir o [contrato de segurança e os testes negativos](sql-gateway-m8-safety.md)
   antes de autorizar a troca. Hoje a M7 compara decisões ao receber os
   parciais. Para enviar linhas é preciso concordar antes do primeiro byte.
3. Se houver justificativa, testar em ambiente isolado uma leitura explícita,
   com entrada imutável, sem roteamento automático. Comparar com a melhor
   configuração local no mesmo orçamento e na mesma carga mista, em pelo
   menos três repetições. Fixar antes o prazo e o teto de custo por lote.
   Exigir resultados idênticos, metas interativas preservadas e ganho de
   capacidade ou prazo dentro do teto, inclusive sob falhas.
4. Em caso de divergência, bloquear novas admissões desse modo, cancelar ou
   drenar tentativas e limpar intermediários. Manter novas consultas no caminho
   local. Escritas distribuídas exigem proposta separada de consistência e
   recuperação.

## Reprodução e verificação

Na raiz, com Go, Python 3.11 ou posterior, OpenSSL e quatro portas livres
a partir de 19872, executar primeiro as referências isoladas.

```sh
go build -tags duckdb_arrow -o bin/curral ./cmd/curral
for t in 1 2 4; do
  python3 -B deploy/scale/m8_local.py --curral-bin ./bin/curral --threads "$t" --phase baseline > "baseline-$t.csv"
done
```

Fixar as metas e então medir a combinação das classes.

```sh
for t in 4 2 1; do
  python3 -B deploy/scale/m8_local.py --curral-bin ./bin/curral --threads "$t" --phase mixed > "mixed-$t.csv" || exit 1
done
awk -F, 'FNR > 1 {n++} FNR > 1 && ($6 > 500 || $13 != "True") {failed=1}
  END {exit (failed || n != 36)}' mixed-4.csv mixed-2.csv mixed-1.csv
```

O [programa](../deploy/scale/m8_local.py) cria credenciais, certificados e
snapshot temporários. A cada inicialização confere o aquecimento de cada
consulta nos dois workers de lote e uma busca curta no worker interativo.
A opção `--phase smoke` usa 4.096 pedidos e
valida resultados e auditoria no CI, sem aprovar desempenho.

Revisão base `880b504e6569` com alterações locais. Go 1.27.5, DuckDB 2.0.1,
Arrow habilitado, agente desabilitado no binário da medição, Python 3.14.10.
SHA-256 do binário `a25eea6974f2859fac4f9c637f1800084c2459b8ccbd8ce2fb1edf89dae020c7`.
SHA-256 da lista de arquivos alterados de código e configuração
`eb367c7af955251de31dbfdb3cec57a0f0dcee3b39a6d4365a330afc2a102c08`,
obtida com o comando abaixo antes de incorporar os resultados.

```sh
git ls-files -mo --exclude-standard -z | sort -z | xargs -0 sha256sum |
  grep -E '\.(go|mod|rego|py|ya?ml|txt)$' | sha256sum
```

O orquestrador verificou a formatação, o diff, os links e o YAML da CI.
Passaram os builds padrão, Arrow e Arrow com agente, `go vet` nas quatro
combinações de tags e `go mod verify`. O `govulncheck` não apontou
vulnerabilidades nas variantes padrão, Arrow e Arrow com agente.

- `go test -race -count=1 -tags duckdb_arrow ./...` com carga mista, cliente
  Python e extensão local para spill. Regressão sem Arrow nos pacotes afetados
  e com agente e detector de corridas nos pacotes de agente e autenticação.
- `python3 -B -m unittest discover -s deploy/scale` com 40 testes, incluindo
  oráculos SQL e rejeição de evidência de auditoria inválida. O ensaio curto
  da M8 passou. Ao repetir a M7 com perda de worker, o trabalho falhou com
  HTTP 503 e a consulta interativa continuou respondendo com HTTP 200.
- A revisão independente levou à validação de todos os tempos de fila,
  reconciliação de IDs extras, aquecimento nos dois workers e distinção
  entre validade e prazo. As medições preliminares foram descartadas.
  O ensaio não usa R2, um segundo host nem um motor externo.
