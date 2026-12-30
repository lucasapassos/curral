# SQL Gateway — pools heterogêneos e roteamento por capacidade

**Decisão local.** Disponibilizar a seleção por capacidade como opção e
manter a rotação por ocupação como padrão. Com dois lotes por segundo,
o maior p99 caiu de 409,86 para 213,23 ms. Com seis, a conclusão no prazo
aumentou de 36 para 42 em 54. Nenhum modo atingiu a meta de lote na maior
carga. As 1.080 consultas interativas dos três modos no ambiente isolado
terminaram no prazo.

## O que muda

O operador pode definir threads, memória gerida e espaço temporário do
DuckDB por worker. O gateway e todos os workers recebem o mesmo mapa
`--worker-resources`, inclusive os IDs de reserva. Cada worker aplica o
perfil de seu ID. Falta de cobertura, entradas repetidas, recursos inválidos,
combinação com limites uniformes e revisões divergentes impedem o registro
normal. Um inventário dinâmico só pode ativar IDs declarados nessa revisão.

A política escolhe a classe antes do escalonamento. A seleção considera
somente workers elegíveis dentro da classe, com vaga e empatados na menor
ocupação relativa. Não há parâmetro público que permita escolher o destino.
O comportamento de `curral serve` permanece igual.

| Modo no gateway | Comportamento |
| --- | --- |
| `off` | Menor ocupação relativa e rotação entre empates. Aceita limites diferentes por worker. |
| `capacity-shadow` | Calcula a preferência e contabiliza as decisões que mudariam. Mantém o despacho original. |
| `capacity` | Usa a preferência quando há evidência recente e consistente. |

A [regra de seleção](sql-gateway-contract.md#routing-history) usa a mediana
das três últimas execuções concluídas da mesma forma de SQL e do mesmo
domínio de autorização. Até 25 ms favorece o menor orçamento, a partir de
100 ms favorece o maior e a faixa intermediária favorece os valores centrais.
Os limiares experimentais foram escolhidos para separar as buscas e janelas
da [referência local](sql-gateway-isolated.md). A pontuação é
`threads × memória em MiB / vagas²`. Ela estima o orçamento por vaga.
O limite de temporários é aplicado pelo DuckDB e fica fora da pontuação.

A pressão é a fração de vagas ocupadas ou reservadas vista pelo gateway.
O modo `capacity` não usa CPU, memória livre ou spill para decidir o destino.
O [ensaio adaptativo](sql-gateway-adaptive.md) avalia o efeito de usar
telemetria recente ao desempatar.
O tempo de resposta inclui o ritmo do consumidor. Uma forma de SQL pode
agrupar parâmetros de custos distintos. Sem três amostras estáveis, o
gateway segue a rotação normal. Se o worker grande estiver cheio, um menor
ainda pode receber uma consulta pesada. O modo não garante que ela cabe
na memória nem repete automaticamente uma falha.

Consulte o [guia de configuração e reversão](sql-gateway.md#heterogeneous-workers).
Em produção, medir primeiro com `capacity-shadow`. Verificar p99 por classe,
recusas, conclusões no prazo, concentração e custo. Mudar só o modo exige
reiniciar o gateway. Mudar o mapa de recursos exige coordenar a revisão inteira.

## Medições locais

Em 26/12/2026, Linux amd64, Core Ultra 7 268V com oito CPUs lógicas e
30 GiB de RAM. Cada ensaio criou o próprio snapshot de dois milhões de
pedidos e 500 mil clientes. Os três modos de cada comparação usaram o
mesmo snapshot, a mesma revisão e uma vaga por worker. O tráfego para
os workers usou mTLS. O lote pesado foi a soma de prefixos da
[janela da M8](sql-gateway-m8.md), com resposta inteira verificada.
A busca retorna uma linha pelo ID. Os resultados excluem o aquecimento.

| Worker | Pool | Threads | Memória DuckDB | Temporários |
| --- | --- | ---: | ---: | ---: |
| `interactive-1` | Interativo | 1 | 128 MiB | 64 MiB |
| `batch-1` | Lote | 1 | 256 MiB | 128 MiB |
| `batch-2` | Lote | 2 | 512 MiB | 256 MiB |

### Preferência com vagas livres

Em loopback, quatro execuções de aquecimento por consulta e três repetições.
Cada repetição combina uma janela e uma busca em série pela mesma identidade
de lote com uma corrente independente de 20 buscas interativas em um segundo.
O [registro da medição](sql-gateway-capacity-serial.jsonl) contém a distribuição
por consulta, os tempos, as esperas e os contadores antes e depois do treino.

| Modo | Janela no menor / maior | Mediana da janela | Busca de lote no menor / maior | Mediana da busca de lote |
| --- | ---: | ---: | ---: | ---: |
| `off` | 2 / 1 | 375,66 ms | 1 / 2 | 4,98 ms |
| `capacity-shadow` | 2 / 1 | 392,86 ms | 1 / 2 | 4,16 ms |
| `capacity` | 0 / 3 | 196,25 ms | 3 / 0 | 5,15 ms |

A simulação indicou quatro mudanças possíveis nos seis despachos medidos
do pool de lote. O modo ativo alterou dois despachos em relação à rotação
que teria feito em cada instante. A ordem da rotação muda com o destino
efetivo, portanto as contagens podem diferir. As 180 buscas interativas
foram executadas exclusivamente pelo worker interativo.

### Pressão sobre as vagas

A [segunda comparação](sql-gateway-capacity-isolated.jsonl) usou cinco
contêineres Podman em rede interna. As cotas de CPU dos três workers
corresponderam às threads da tabela e os tetos de memória dos respectivos
contêineres foram 768, 1.024 e 2.048 MiB, sem swap. O gateway e o gerador
receberam uma CPU cada. Cada servidor recebeu uma cópia local do snapshot.
Não havia fila. As chegadas que excederam as vagas disponíveis contam
contra a meta.

Após quatro aquecimentos por classe, três repetições alternaram janelas
de três segundos com dois e seis lotes por segundo. As buscas chegaram a
20/s. Mantivemos as [metas anteriores](sql-gateway-isolated.md) de 99%
das buscas corretas em até 100 ms e 95% dos lotes em até 500 ms por janela.
Os p99 apresentados são os maiores entre as janelas, apenas para respostas
válidas. Para essas amostras pequenas, correspondem aos máximos.

| Lotes/s | Modo | Lotes no prazo | Menor / maior | HTTP 503 | p99 do lote | p99 da busca |
| ---: | --- | ---: | ---: | ---: | ---: | ---: |
| 2 | `off` | 18/18 | 9 / 9 | 0 | 409,86 ms | 10,32 ms |
| 2 | `capacity-shadow` | 18/18 | 9 / 9 | 0 | 421,41 ms | 9,61 ms |
| 2 | `capacity` | 18/18 | 0 / 18 | 0 | 213,23 ms | 10,44 ms |
| 6 | `off` | 36/54 | 18 / 18 | 18 | 433,39 ms | 11,51 ms |
| 6 | `capacity-shadow` | 36/54 | 18 / 18 | 18 | 431,57 ms | 9,60 ms |
| 6 | `capacity` | 42/54 | 15 / 27 | 12 | 435,18 ms | 16,79 ms |

Na carga menor a preferência concentrou os lotes no worker maior. Com seis
chegadas por segundo, o menor absorveu 15 consultas e o maior executou 27.
Em cada repetição o modo ativo concluiu 14 de 18, contra 12 de 18 nos demais.
A vazão mediana de lotes válidos subiu de 4,00 para 4,34/s, incluindo o tempo
de conclusão após o fim das chegadas. O maior p99 do lote aumentou 1,79 ms.
As recusas ocorreram antes de chegar ao worker. Não houve resultado incorreto
ou evento de falta de memória nos contêineres.

O ensaio não identifica a taxa máxima sustentável entre dois e seis lotes/s.
Há apenas três repetições por cenário, em ordem fixa. O kernel, o armazenamento
e os núcleos físicos são compartilhados. As duas classes têm reservas separadas
e foram usadas respostas escalares. Não extrapolar para transferências grandes
ou máquinas independentes.

## Reprodução

Na raiz do projeto, com Python 3.11 ou posterior, OpenSSL e cinco portas
livres a partir de 19900, execute o [ensaio em loopback](../deploy/scale/capacity.py)
e o [verificador](../deploy/scale/test_capacity.py).

```sh
go build -tags duckdb_arrow -o bin/curral ./cmd/curral
python3 -B deploy/scale/capacity.py --curral-bin ./bin/curral > capacity.jsonl
python3 -B deploy/scale/test_capacity.py < capacity.jsonl
```

Para reproduzir a parte com contêineres, use a
[rede isolada](../deploy/scale/ISOLATED.md#heterogeneous-capacity-routing).
O CI verifica o caminho local com 4.096 linhas. O teste curto cobre
integridade, auditoria e métricas. A avaliação de desempenho usa a carga
maior e deve ser repetida com dados representativos antes da adoção.

## Controle da entrega

Revisão base `880b504e6569` com as alterações locais, Go 1.27.5, DuckDB
2.0.1 e Arrow. A execução completa de `go test -race -count=1 -tags duckdb_arrow ./...`
incluiu os cenários mistos, integração Python e a extensão local de spill.
Também passaram os pacotes afetados sem Arrow e a regressão com agente.

Após a revisão independente, o orquestrador repetiu os testes de cluster,
workers, capacidade, gateway, recursos, spill e leitura protegida nos pacotes
afetados, com detector de corridas e na variante sem Arrow. A validação
cobriu a configuração efetiva do DuckDB, a rejeição de perfil divergente
e a invalidação de preferências na fila se uma instância perder elegibilidade.
Os builds, as quatro combinações de `go vet`, `go mod verify` e 75 testes
Python passaram. O `govulncheck` não apontou vulnerabilidades nas variantes
Arrow e Arrow com agente.

O gerador verifica a identidade, o hash da consulta e a instância nos dois
lados do despacho. O verificador serial exige revisões iguais e reconcilia
observações e decisões por classe. O ensaio em contêineres separa a cobertura
do aquecimento da distribuição medida. A evidência é local e sintética.
Continuam pendentes máquinas independentes, R2 e custos reais.
