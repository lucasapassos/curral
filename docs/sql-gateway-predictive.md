# SQL Gateway — reserva antecipada para rajadas recorrentes

**Decisão local.** Manter `classic` como padrão. Usar uma reserva fixa
quando a primeira consulta de cada série tem prazo curto. Para lotes
periódicos que toleram três rajadas de aprendizado, testar a previsão
com o tempo de partida do ambiente. A reação à demanda consumiu menos
tempo de alocação e deixou as consultas curtas de lote esperando quase
três segundos neste cenário.

## Resultados de 26 de dezembro de 2026

Uma execução local por perfil, com cinco rajadas e uma sexta omitida.
As medianas medem o tempo até o último byte da consulta curta de lote.
Para comparar com o [ensaio de roteamento](sql-gateway-adaptive.md),
aplicamos limites de análise de 500 ms para essa consulta e 100 ms para
a interativa. O gateway manteve a fila com timeout de 5 s.

| Perfil | Rajadas 1 a 3 | Rajadas 4 e 5 | Lote até 500 ms | Interativa até 100 ms | Alocação extra em 84 s | Partidas e paradas na janela |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Adaptativo, `warm=0` | 2.935,9 ms | 2.933,7 ms | 0/5 | 5/5 | 33,535 s | 5 e 5 |
| Adaptativo, `warm=1` | 4,7 ms | 5,1 ms | 5/5 | 5/5 | 84,000 s | 0 e 0 |
| Preditivo, `warm=0` | 2.935,9 ms | 11,2 ms | 2/5 | 5/5 | 49,729 s | 6 e 6 |

As 30 consultas curtas retornaram HTTP 200 e o valor esperado. A
interativa mais lenta levou 15,642 ms. Os 15 fluxos de lote chegaram ao
fim com a contagem de linhas esperada. A reserva fixa já estava ativa no
início da janela. O controlador preditivo iniciou o segundo worker por
demanda nas três primeiras rajadas e antecipou as três partidas seguintes.

Na quarta e na quinta rajadas havia dois workers disponíveis antes da
chegada. As consultas curtas de lote levaram 16,593 e 5,757 ms.
A sexta partida antecipada ficou sem trabalho. Nos 18 s finais, essa
previsão consumiu 7,341 s de alocação até o encerramento do worker.
Incluindo esse erro, o modo preditivo usou **40,8% menos tempo de
alocação adicional** que a reserva fixa e **48,3% mais** que o reativo.

[Registros por perfil em JSONL](sql-gateway-predictive-results.jsonl)
incluem latências, capacidade antes de cada rajada e motivos das partidas.
`allocated_seconds` soma o tempo de vida de `batch-2` dentro da janela,
incluindo partida e drenagem. A medida exclui os workers de base e os
gateways. Consumo de CPU, tempo ocioso exato e custo monetário exigem
medições próprias. `first_ready_to_drain_seconds` mede o intervalo entre
a primeira confirmação de disponibilidade e a retirada do inventário,
sem descontar possíveis interrupções intermediárias.

## Como reproduzir

Preparar a sessão Linux de acordo com o [guia de operação](../deploy/scale/AUTOSCALE.md#predictive-scaling).
Na raiz do repositório, executar

```sh
python3 -B deploy/scale/autoscale_compare.py --curral-bin bin/curral \
  --base-port 19860 > forecast.jsonl
```

Três controladores em loopback compartilham um snapshot sintético de
100 mil linhas em modo somente leitura. Cada gateway tem um worker
interativo e um ou dois de lote, com uma vaga por worker. Cada worker
tem um escopo systemd com uma CPU, 768 MiB de memória e swap desabilitada.
As janelas começam com quatro segundos de diferença para espaçar os
fluxos grandes e reduzir o viés do ciclo de sondagem.

Em cada perfil, as chegadas começam no segundo 1 e se repetem a cada
14 s. Um cliente lento retém um fluxo de 65.536 linhas por cerca de 3 s.
Enquanto ele ocupa uma vaga, outros dois clientes fazem uma consulta de
lote e uma interativa. O relógio das consultas curtas começa após a
primeira linha do fluxo. O ensaio verifica o retorno ao piso de cada
pool e o encerramento com inventário vazio.

O controlador lê métricas a cada 250 ms. A expansão exige quatro
amostras de demanda. A redução usa oito amostras de histórico e oito
de baixa utilização, com limite de utilização zero e intervalo mínimo
de um segundo entre mudanças. O roteamento adaptativo permanece desligado.

## Operação e limites

Ativar `--scaling-mode predictive --forecast-lead 4` no controlador local.
Cada pool aprende o período médio dos dois últimos intervalos entre
três rajadas, com tolerância de 15% e evidência de fila ou excesso de
demanda. A previsão pode antecipar um worker acima de `min + warm`,
respeitando `max`, a telemetria e os recursos disponíveis. A política
[adaptativa](sql-gateway-autoscaling.md) continua reagindo a demanda e
pressão. O histórico fica em memória e se perde ao reiniciar.

A antecedência de quatro segundos foi fixada para o ensaio. Os tempos
de partida observados variaram de 0,759 a 2,528 s. Atrasos de sondagem,
mudanças de snapshot e disputa de recursos no mesmo host podem alterar
esses valores. As duas chegadas previstas são uma amostra pequena.
O [ensaio de calibração automática](sql-gateway-calibration.md) inclui
períodos irregulares e partidas mais lentas. A validação em máquinas independentes da
[M5](sql-gateway-m5.md) continua pendente.
