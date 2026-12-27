# SQL Gateway — roteamento adaptativo

**Decisão local.** Manter o roteamento adaptativo opcional. Com a CPU do
worker maior saturada, o gateway desviou os dez lotes para o menor e voltou
a usar o maior após a recuperação. O maior tempo de lote sob pressão caiu
de 470,20 para 457,58 ms. Uma janela curta por modo permite verificar a
troca de destino, mas é insuficiente para concluir que o ganho se repete.

## Quando o destino muda

Para uma consulta pesada com histórico estável, o modo `capacity` prefere
o worker com maior orçamento por vaga entre os empatados na menor ocupação
relativa. Em `adaptive`, se esse worker estiver sob pressão, a escolha pode
recair sobre outro com menos recursos. Políticas, cotas, vagas e filas
continuam valendo. Cada consulta SQL geral ocupa um único worker.

O recurso é opcional. O padrão continua sendo `off`. O modo
`adaptive-shadow` simula a decisão e despacha pela rotação usual. Para
comparar com a seleção estática, observe a dimensão `pressure` do contador
`curral_gateway_routing_adaptive_total`. Em particular, `avoided` registra
que a seleção por pressão difere da seleção por capacidade. Para comparar
com a rotação, observe a dimensão `decision`. Em simulação, as duas
dimensões podem indicar mudanças diferentes para a mesma consulta.

| Sinal | Limiar experimental | Medição |
| --- | ---: | --- |
| CPU | 90% | Variação de `usage_usec` dividida pelo tempo e pela cota de CPU do cgroup |
| Memória | 85% | `memory.current / memory.max`, incluindo cache de páginas |
| Temporários | 75% | Soma dos tamanhos lógicos dos arquivos regulares diretamente no diretório privado de spill, dividida pelo limite do perfil do DuckDB |

Um único limiar atingido indica pressão. Se todos estiverem sob pressão
ou faltar telemetria válida de qualquer candidato empatado, vale a regra
de capacidade. Uma consulta sem histórico suficiente segue a rotação.
A telemetria expira em cinco segundos, contando a idade no worker e todo
o tempo da sondagem. Perder a telemetria mantém a prontidão. Perder a
sondagem retira o worker da seleção.

A [configuração](sql-gateway.md#enable-adaptive-routing) exige pools dedicados,
perfis completos, métricas locais no gateway e, para observar pressão,
`--worker-telemetry` em cada worker com cgroup v2 e limites finitos.
O [contrato](sql-gateway-contract.md#routing-history) detalha o cálculo
e a validação das amostras.

## Ensaio local

Em 26/12/2026, um único host Linux executou um gateway, três workers e um
gerador de carga em contêineres rootless separados. O pool interativo tinha
um worker de uma CPU. O pool de lote tinha um worker de uma CPU e outro de
duas. Cada worker tinha uma vaga. Os três modos usaram a mesma imagem,
binário, revisão e cópia de dados sintéticos com dois milhões de pedidos.
O [procedimento de reprodução](../deploy/scale/ISOLATED.md#adaptive-routing-under-cpu-pressure)
gera um [JSONL com as medições](sql-gateway-adaptive-results.jsonl).

Após quatro aquecimentos por classe, cada janela de cinco segundos ofereceu
100 buscas interativas com prazo de 100 ms e dez consultas de janela com
prazo de 500 ms. A segunda janela ocorreu durante duas tarefas intensivas
em CPU no cgroup de `batch-2`. A última começou após a queda da pressão.
As atribuições foram conferidas na auditoria. Com apenas dez lotes em cada
janela, o p99 observado corresponde ao maior tempo de resposta válido.

### Resultados

A tabela mostra o maior tempo por janela e a distribuição dos dez lotes
sob pressão. O worker menor é `batch-1` e o maior é `batch-2`.

| Modo | Antes | Sob pressão | Após recuperação | Lotes no menor / maior sob pressão |
| --- | ---: | ---: | ---: | ---: |
| `capacity` | 223,20 ms | 470,20 ms | 222,57 ms | 0 / 10 |
| `adaptive-shadow` | 430,34 ms | 472,63 ms | 435,16 ms | 5 / 5 |
| `adaptive` | 216,97 ms | 457,58 ms | 221,32 ms | 10 / 0 |

Os 90 lotes e as 900 buscas ficaram dentro dos respectivos prazos. O
maior p99 interativo entre as nove janelas foi 10,96 ms. Não houve
recusas nem eventos de falta de memória.

As leituras de CPU do worker maior durante a pressão ficaram entre
99,5% e 100% da cota nos três modos. No modo ativo, a pressão mudou a
preferência estática em dez decisões. Em uma delas a rotação já escolheria
o menor, portanto houve nove alterações em relação à rotação. Na simulação,
cinco das dez decisões teriam mudado em relação à rotação. O modo ativo
destinou os dez lotes iniciais e os dez finais ao worker maior.

## Limites da decisão

A coleta de CPU usa uma média de cerca de um segundo e a sondagem ocorre
a cada dois segundos. Rajadas curtas podem passar despercebidas. A memória
disponível informada é a folga até o limite local do cgroup, que pode ter
limites adicionais em grupos ancestrais. O uso de disco pode variar entre
coletas. Os sinais abrangem o cgroup ou o diretório inteiro e não permitem
atribuir consumo a uma consulta individual.

A comparação exercita pressão de CPU. Para memória e spill, os testes usam
leituras sintéticas e casos de fronteira. Antes de ampliar o uso, repetir
com cargas representativas, pressão de memória e disco separadas, mais de
um gateway e máquinas independentes. O aceite multinó da [M5](sql-gateway-m5.md)
continua em aberto.
