# SQL Gateway — nós isolados no mesmo host

**Decisão local.** Preservar o pool interativo e dimensionar o de lote
separadamente. A ampliação horizontal e a vertical dobraram o número de
lotes entregues no prazo. Com o mesmo orçamento de lote, a opção vertical
teve a menor latência neste ensaio. A execução distribuída de uma única
consulta continua condicionada aos [critérios da M8](sql-gateway-m8.md).

## Critérios da comparação

Em 26/12/2026 o ensaio usou Linux amd64 em um Core Ultra 7 268V com oito
CPUs lógicas e 30 GiB de RAM. Cada servidor e o gerador rodaram em contêineres
Podman sem privilégios, com rede interna, limites cgroup v2 e swap desativada.
O gerador chamou o gateway por HTTPS e o gateway chamou os workers por mTLS.
Cada servidor recebeu uma cópia somente leitura do snapshot no mesmo caminho
interno. O programa verificou os hashes das cópias. O host, o armazenamento
físico e o kernel continuam compartilhados.

A consulta de lote usa a [janela da M8](sql-gateway-m8.md) em 16 grupos,
com dois milhões de pedidos sintéticos. A consulta curta busca uma linha por ID
no outro pool. As duas devolvem um inteiro conferido no cliente. A fila está
desativada. O gateway pode recusar um lote quando todas as vagas estão ocupadas.
O relógio começa na chegada programada, inclusive para recusas e atrasos.
O cliente permite até 16 requisições em voo por classe.

Na referência com um worker por classe, alternamos janelas de três segundos,
três vezes por classe. As 180 buscas a 20/s terminaram em até 12,85 ms e os
18 lotes a 2/s em até 410,72 ms. Mantivemos as metas da M8 para a comparação
mista, com o critério percentual de lotes da M5. Cada janela precisa ter
pelo menos 99% das buscas corretas em até 100 ms e 95% dos lotes corretos em
até 500 ms. Um único atraso em 12 lotes já reprova a janela.

| Configuração de lote | Workers | CPUs por worker | Memória por contêiner | Vagas por worker | Threads DuckDB | Memória DuckDB | Temporários |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Inicial | 1 | 1 | 1.024 MiB | 1 | 1 | 384 MiB | 256 MiB |
| Horizontal | 2 | 1 | 1.024 MiB | 1 | 1 | 384 MiB | 256 MiB |
| Vertical | 1 | 2 | 2.048 MiB | 2 | 2 | 768 MiB | 512 MiB |

A tabela apresenta limites por processo. As duas ampliações igualam o total
de CPU, memória, temporários e vagas de lote. O worker interativo e o gateway
recebem cada um 1 CPU e 768 MiB. O gerador recebe 1 CPU e 384 MiB.
O worker interativo mantém uma vaga. As configurações de DuckDB fazem parte
da revisão comum, portanto a opção vertical muda também os limites internos
do DuckDB interativo, mantendo a cota física desse contêiner. A comparação
mede os efeitos das configurações completas.

## Carga mista

Em cada configuração foram três janelas de três segundos com 20 buscas e
4 lotes por segundo. As duas últimas colunas mostram o maior p99 entre as
janelas, calculado só sobre respostas válidas. Com 60 buscas e 12 lotes
oferecidos por janela, esses p99 coincidem com os máximos observados.

| Configuração | Buscas no prazo | Lotes no prazo | HTTP 503 | p99 buscas | p99 lotes |
| --- | ---: | ---: | ---: | ---: | ---: |
| Inicial | 180/180 | 18/36 | 18 | 19,44 ms | 475,86 ms |
| Horizontal | 180/180 | 36/36 | 0 | 10,46 ms | 420,08 ms |
| Vertical | 180/180 | 36/36 | 0 | 10,06 ms | 217,11 ms |

O gateway recusou 18 lotes antes do despacho na configuração inicial.
Não houve HTTP 429, resultado incorreto ou perda de chegada. As duas
ampliações passaram nas três janelas. Na horizontal, cada worker executou
18 lotes. A maior espera por admissão foi 0,031 ms nas buscas e 0,015 ms
nos lotes concluídos.

| Configuração | Lotes válidos/s | CPU total de lote | Maior pico por worker de lote | RX / TX somados nos workers de lote |
| --- | ---: | ---: | ---: | ---: |
| Inicial | 2,00 | 7,075 s | 286,9 MiB | 26.585 / 15.545 bytes |
| Horizontal | 3,83 | 14,084 s | 321,6 MiB | 53.794 / 31.513 bytes |
| Vertical | 4,00 | 14,008 s | 272,3 MiB | 47.600 / 25.516 bytes |

A vazão é a mediana por janela até a conclusão da última resposta. Na
horizontal o último lote terminou após o fim das chegadas, dentro do prazo
individual. O tempo de CPU somado por lote válido foi próximo de 0,39 s
nos três casos. O snapshot ocupou 2.633.728 bytes por cópia. A replicação
ocorreu antes das medições de rede. Os contadores cobrem consultas com
resultado escalar, sem redistribuição de linhas entre workers.

## Limite de uma consulta

O segundo ensaio dobrou a entrada para quatro milhões de pedidos. Cada
perfil repetiu a janela três vezes em série, incluindo a primeira leitura
após a inicialização. Todas as cópias partiram do mesmo arquivo de 4.730.880
bytes. O worker recebeu 1 CPU, uma vaga e 1.024 MiB no cgroup. O limite de
memória do DuckDB e a cota de temporários variaram separadamente.

| Memória DuckDB | Temporários | Respostas corretas | Mediana até a resposta | Pico do contêiner |
| ---: | ---: | ---: | ---: | ---: |
| 64 MiB | 1 MiB | 0/3 | 46,61 ms até o erro | 112,4 MiB |
| 64 MiB | 256 MiB | 3/3 | 641,65 ms | 175,9 MiB |
| 384 MiB | 1 MiB | 3/3 | 446,70 ms | 324,1 MiB |

As três falhas foram HTTP 400 com erro de alocação do DuckDB e categoria 33
na auditoria do worker. A categoria cobre memória e temporários e, sozinha,
não distingue a causa. Não houve evento de falta de memória no cgroup.
Nos outros perfis, cada resposta devolveu a soma esperada
`15749983000000`. Aumentar somente a cota de temporários permitiu terminar
a consulta. Aumentar somente a memória permitiu também cumprir 500 ms nas
três execuções. O ensaio não mediu quantos bytes foram gravados em spill.

O limite foi induzido em dados sintéticos. Esse resultado justifica ajustar
o nó antes de dividir uma consulta. A validação da [M5](sql-gateway-m5.md)
em hosts independentes, o custo real de replicação e a necessidade de um
executor externo continuam em aberto. Não houve acesso a R2 ou ao Trino.

## Validação e reprodução

O [procedimento local](../deploy/scale/ISOLATED.md) descreve os comandos e
a coleta. Os [resultados em JSONL](sql-gateway-isolated-results.jsonl)
registram revisões, hashes, orçamentos, desfechos, tempos de admissão e
contadores por contêiner. Os contadores incluem a coleta sequencial,
sondagens e tráfego de controle. Os picos de memória são cumulativos desde
a criação do contêiner. A interface virtual não mede custo de rede externa.

A revisão base é `880b504e6569` com as mudanças locais. O executável usado
pelos contêineres foi compilado com Go 1.27.5 e Arrow na imagem local
`golang:1.27-trixie`. O binário compilado no host exigia versões de glibc
ausentes na imagem. SHA-256 do executável usado nas medições
`ce647d6f411e0ac372e4eabe91b53cfdff83ec9a69bfae7fc102e1d4773de718`.

O orquestrador executou a suíte Go completa com `-race -tags duckdb_arrow`,
carga mista, cliente Python e extensão local de spill, a regressão sem Arrow e
a variante com agente nos pacotes afetados. Passaram os builds padrão,
Arrow e Arrow com agente, `go vet` nas quatro combinações de tags,
`go mod verify` e os 65 testes Python. O `govulncheck` não apontou
vulnerabilidades na variante Arrow.

A revisão independente identificou que um worker poderia executar somente
o aquecimento e ainda aparecer na contagem. A versão medida exclui esses
IDs das contagens e dos máximos de espera. A auditoria confere a classe,
a origem da decisão, o hash SQL, a identidade, a instância e a revisão.
As recusas de capacidade só são aceitas como tal se não houver execução.
A validação rejeita respostas incompletas e evidência truncada ou duplicada.
O ensaio curto com três workers passou após essas correções.
