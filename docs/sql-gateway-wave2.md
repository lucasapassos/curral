# Gateway SQL · Onda 2

A [Onda 1](sql-gateway-wave1.md) mostrou que a queda do gateway podia
reter uma cota mesmo após a saída do worker. Também mostrou que uma
réplica extra podia chegar no fim da rajada. Esta etapa valida a recuperação
de reservas já gravadas e avalia quando antecipar ou adiar uma partida.

Consulte o [roteiro do laboratório](../deploy/lab/README.md#onda-2)
e os [resultados agregados](sql-gateway-wave2-results.json). Os ensaios
usaram dados sintéticos em um único host Linux. O cluster local usou
kind com três nós de execução e contêineres Podman rootless.

## M30 · Recuperação do gateway

Para uma instalação nova com cotas coordenadas e PVCs Linux exclusivos,
use `gateway.journal=true` na release da aplicação. A opção vem desativada.
Cada gateway guarda os dados mínimos da reserva em seu próprio volume
antes de encaminhar a consulta. No reinício, exige uma confirmação de
cancelamento do mesmo worker ou uma prova válida de encerramento pelo
sucessor imediato. O operador preserva o inventário necessário durante a
recuperação. Veja o [procedimento operacional](sql-gateway-recovery.md#gateway-restart-recovery).

O ensaio local usou dois gateways e um coordenador em memória.
Interrompemos uma exportação de dez milhões de linhas, bloqueamos novas
conexões ao pool de lote com NetworkPolicy e substituímos o gateway.

| Momento | Resultado observado |
|---|---|
| Antes da falha | A identidade ocupada recebeu 429 no outro gateway. |
| Reinício sob isolamento | Uma reserva pendente, gateway ausente do Service e nova tentativa com 429. A consulta interativa no par respondeu 200. |
| Rede restaurada | Uma reconciliação, zero pendências e 200 para a mesma identidade. Worker e coordenador mantiveram os contêineres originais. |
| Verificação final | Dois endpoints prontos, quatro consultas válidas e registros de auditoria anteriores preservados. |

A leitura da exportação interrompida expirou no port-forward. O teste
verificou separadamente a saída do contêiner do gateway no nó.
O cliente deve descartar respostas parciais. A recuperação não reenvia SQL.

### Risco residual aceito

Para esta versão, aceitamos o risco de intervenção manual entre a concessão
da cota e a persistência local. A decisão mantém os limites de concorrência
mesmo quando não há certeza sobre o estado da execução. O aceite não
substitui a homologação em máquinas independentes.

Entre o coordenador conceder a cota e o gateway
concluir a gravação, uma falha ainda pode deixar uma reserva sem registro
local. Um registro incompleto impede a inicialização. Uma origem ausente,
a perda da prova do worker ou uma falha persistente de armazenamento
podem impedir que o gateway retorne ao Service. Investigue antes de
alterar a época. A persistência também adiciona escritas síncronas por
consulta. O custo depende do armazenamento.

Em um ensaio separado, com coordenador em memória, mTLS em loopback e
Btrfs local, o p99 entre a concessão e a sincronização do arquivo e do
diretório foi de 1,82 ms, 5,75 ms e 17,22 ms com 1, 4 e 16 solicitações
simultâneas, respectivamente. Foram 2.000 amostras por cenário. O maior
valor observado foi 73,95 ms. Não há limite de tempo garantido para a
gravação nem expiração automática da cota retida.

### Recuperação de cota retida

1. **Confirme o sintoma.** Execute `curral cluster diagnose`, `queries` e
   `queues` em [cada gateway](sql-gateway-admin.md#inspect-a-shard).
   Correlacione as recusas 429 com a auditoria, as cotas configuradas e
   as consultas em execução. Um 429 isolado pode ser legítimo. As leituras
   são agregadas. Zero consultas no gateway não prova que o worker parou.
2. **Tente reconciliar na mesma época.** Restaure a comunicação com
   o coordenador e o worker original, o inventário e o volume do gateway.
   Se o etcd perdeu quórum, restaure o quórum com os dados originais.
   Acompanhe [as métricas do journal](sql-gateway-recovery.md#gateway-restart-recovery).
   Se a reserva for liberada, valide os limites nos dois gateways e encerre
   o incidente. Um journal vazio não exclui uma concessão sem registro.
3. **Se a cota continuar retida sem prova recuperável**, programe uma
   indisponibilidade de todo o grupo que compartilha as cotas. Bloqueie
   novas solicitações, inclusive em conexões abertas. Drene o trabalho
   conhecido e preserve auditorias, volumes e registros. Pare primeiro
   os gateways e operadores, depois os workers. Comprove a saída dos
   processos antigos em todos os nós antes de substituir os coordenadores.
   Se um nó estiver inacessível e puder continuar executando, mantenha
   a entrada fechada. Não use a remoção do Pod como prova.
4. **Troque a geração conforme o backend.** Em [memória](sql-gateway.md#coordinate-dedicated-pools-across-gateways),
   inicie um único coordenador com arquivo de época novo. Com
   [etcd](sql-gateway-coordination.md#failure-and-recovery), após encerrar
   todos os coordenadores antigos, inicialize uma chave inédita uma única
   vez com `--etcd-init` e use novos caminhos de publicação da época.
   Reiniciar apenas os coordenadores preserva a cota no etcd. Não edite
   a chave antiga nem apague registros do journal. Se houver registros
   pendentes ou corrompidos, preserve o diretório antigo e use um novo
   diretório privado somente após comprovar o encerramento de toda a geração.
5. **Reabra de forma controlada.** Distribua a mesma época e revisão a
   todos os participantes. Restaure coordenadores, workers e gateways
   conforme o [guia do chart](../charts/curral/README.md). Confira os
   endpoints e a continuidade da auditoria. Com uma identidade de teste
   limitada a uma consulta, mantenha um lote ativo, espere 429 no outro
   gateway e confirme 200 após o término. Só então reabra o tráfego.

Não repita automaticamente uma consulta de resultado incerto. O comando
`curral cluster drain` reduz o pool em um worker e não realiza a drenagem
global descrita acima.

## M31 · Calibração de rajadas

O operador aprende com três partidas bem-sucedidas. Para ocupação alta
com vagas livres, pode aguardar até o horizonte de partida desde a primeira
amostra de alta utilização, limitado a 15 s. Saturação, fila, recusas,
espera elevada e pressão de recursos continuam permitindo reação.
A decisão de antecipar exige histórico regular, evidência de sobrecarga,
confiança e orçamento. Os eventos do operador incluem motivo, número de
partidas, horizonte estimado, vagas em uso, fila e saldo disponível.

### Simulação com a política do operador

O replay usa relógio virtual, uma fila FIFO, quatro vagas por worker,
serviço de 500 ms por consulta e dois segundos por partida. Seis rajadas
regulares começam com 90 s de intervalo. O custo ocioso soma os segundos
em que cada worker adicional ficou sem trabalho.

| Série regular | Consultas que esperaram | Espera acumulada | Espera máxima | Ociosidade adicional |
|---|---:|---:|---:|---:|
| Reativa | 168 | 186 s | 2 s | 250,5 s |
| Preditiva | 84 | 96 s | 2 s | 288 s |

A previsão reduziu a espera acumulada em 48,4% e acrescentou 37,5
worker-segundos ociosos. Houve quatro partidas por previsão, uma sem uso
depois da última rajada. Os controles com orçamento de zero e quatro
segundos se comportaram como a política reativa. A série irregular e a
carga contínua não dispararam previsões.

Em um segundo cenário, sete de oito vagas ficaram ocupadas por quatro
segundos. Com três partidas de referência, a política evitou uma réplica
que ficaria ociosa por 42 s. As 56 consultas foram atendidas sem fila nos
dois modos. Quando a ocupação persistiu e subiu para dez vagas, ambos os
modos atenderam as 272 consultas sem fila. O perfil padrão do chart tem
uma vaga por worker e até dois workers por pool. Nesse perfil, o adiamento
por ocupação parcial não se aplica ao primeiro aumento de capacidade.

O autoscaling continua exclusivo do Kubernetes. O replay roda localmente
sem criar processos de execução. A [expansão manual](../deploy/cluster/MANUAL.md)
continua disponível em Docker e instalações avulsas.

### Rajadas no cluster local

Cada rodada inicia um lote longo e, com ele ativo, envia uma interativa
e um segundo lote curto. O segundo lote usa uma CTE para que o primeiro
gateway consultado mantenha a execução no próprio grupo. Assim, uma vaga
livre no outro grupo não mascara a fila local. O cliente mede o tempo da
segunda consulta de lote via port-forward. O número de vagas é lido
imediatamente antes do lote longo. São quatro rodadas espaçadas por 72 s.

A primeira série revelou um problema que o replay da política isolada
não exercita. O operador consulta métricas a cada segundo, e o gateway
relê o inventário a cada dois segundos. Durante uma mudança normal de
réplicas, a geração anterior podia apagar todo o histórico de recorrência.
Na quarta rodada o operador reagiu à fila (`backlog`), ainda com uma vaga
no início da carga e com confiança zero.

O operador passou a preservar a observação de demanda durante até três
segundos quando reconhece sua própria transição de uma geração e o mesmo
processo de gateway. Não decide nem remove réplicas com o inventário
desatualizado. Perda de comunicação, divergência persistente, troca de
processo ou recuperação de cotas desarmam a previsão. Depois da correção,
recriamos os gateways para iniciar a segunda série com histórico limpo.

| Rodada | Vagas antes da chegada, primeira série | Lote curto, primeira série | Vagas antes da chegada, após correção | Lote curto, após correção |
|---|---:|---:|---:|---:|
| 1 | 1 | 4,737 s | 1 | 4,379 s |
| 2 | 1 | 4,467 s | 1 | 2,917 s |
| 3 | 1 | 4,375 s | 1 | 4,222 s |
| 4 | 1 | 2,470 s | 2 | 0,010 s |

Na segunda série, o operador mediu três partidas de 2,032 s, 1,021 s
e 3,079 s. A confiança calculada foi 0,985. A expansão por previsão
ocorreu sem consultas ativas ou em fila, 5,73 s antes da chegada estimada.
O worker levou 3,04 s para ficar pronto. Restaram 13 dos 20 segundos de
orçamento de antecipação. A quarta chegada encontrou duas vagas e o lote
curto concluiu em 10 ms enquanto o longo continuava ativo. Todas as
interativas e todos os lotes foram validados nas duas séries. Ao fim da
quarta rodada, o operador reduziu o pool para uma réplica após o período
de ociosidade.

Os testes Go concorreram pelo host durante parte da primeira série.
A diferença de latência entre as duas quartas rodadas é uma observação
única, sujeita a variação no agendamento dos Pods e na carga da máquina.
O motivo registrado e a capacidade medida antes da chegada comprovam a
antecipação neste ensaio. A frequência de acertos, o custo em produção e a
vazão máxima ainda exigem medições com cargas representativas.

## Verificações

Passaram 261 testes Python, nove verificações do chart, lint do Helm,
Ruff, formatação, verificação dos módulos e `go vet` com e sem Arrow.
As suítes Go padrão e com `-race -tags duckdb_arrow` passaram em 20
pacotes com testes por configuração. Os cenários de recuperação cobrem
resposta de cancelamento divergente, prova do sucessor, indisponibilidade,
liberação sem confirmação, armazenamento inválido e reinício durante
transição do inventário. A validação da recuperação com etcd em máquinas
físicas independentes continua pendente.
