# SQL Gateway — autoscaling adaptativo por pool

**Decisão local.** Manter o modo clássico como padrão. Usar o modo
adaptativo para testar cargas em que uma consulta pode saturar a CPU
mesmo com vagas livres. Para rajadas curtas, reservar workers com
`warm` quando o tempo de reação exceder o prazo de atendimento.

## O que mudou

O controlador [`autoscale.py`](../deploy/scale/autoscale.py) gerencia
um gateway local e um conjunto de processos autorizados por pool. A opção
`--scaling-mode adaptive` usa os sinais de [pressão do worker](sql-gateway-adaptive.md),
a espera média na fila, recusas HTTP 503, ocupação e o pico recente de
requisições ativas e enfileiradas. O operador define os IDs, o piso, a
reserva aquecida e o máximo de cada pool. O controlador verifica limites
de CPU, memória e swap antes de publicar o worker no inventário.

**Crescimento.** A demanda persistente pode acionar a expansão mesmo se
a telemetria estiver incompleta. Para expandir só por pressão de recursos,
todos os workers elegíveis do pool precisam ter trabalho e telemetria
válida. Pelo menos um deles precisa indicar pressão a cada observação por
cinco segundos ou mais, respeitando também o mínimo de amostras configurado.
Essa duração evita que várias leituras de uma única sondagem bastem para
criar um worker. Os eventos registram o motivo como `demand` ou `pressure`.

**Redução.** O controlador exige um período de baixa demanda com todos os
workers abaixo dos limiares e calcula a ocupação que o pico recente
representaria após a remoção. Se o resultado atingir o limiar de expansão,
o pool mantém o tamanho. O candidato deve estar ocioso. Após retirá-lo do
inventário, o controlador espera o gateway reconhecer a nova geração e
confirma em uma leitura posterior que o worker deixou de receber consultas
e ficou sem reservas. Só então envia SIGTERM.

A decisão de ampliar o pool é independente da escolha de destino de cada
consulta. O parâmetro `--routing-mode` continua em `off` por padrão. Um
worker recém-criado atende consultas futuras. A consulta em andamento
continua no worker original.

## Validação local

Em 26/12/2026, executei os cenários abaixo em sequência em um host Linux,
com dados sintéticos e processos isolados em cgroups v2 do systemd. Cada
worker recebeu uma CPU, 768 MiB de RAM e swap desativado. O DuckDB recebeu
uma thread, 128 MiB de memória gerida e 1 GiB para arquivos temporários.
O pool interativo tinha um worker. O de lote começou com um e podia chegar
a dois. A comunicação interna usou mTLS.

| Cenário | Condição para crescer | Condição verificada antes de reduzir |
| --- | --- | --- |
| Fila | Uma vaga ocupada por um cliente lento e uma consulta esperando | A segunda transmissão ficou aberta por pelo menos cinco segundos. Remover um worker projetaria ocupação de 100%. |
| CPU | Uma consulta por vez, quatro vagas e nenhuma consulta esperando | A carga sintética terminou e o pool voltou a ficar ocioso, sem pressão. |

A demonstração usa intervalo de 250 ms, quatro amostras altas, oito baixas,
histórico de 12 amostras e estabilização de dois segundos. O limiar de
redução é 50% no cenário de fila e zero no de CPU. O cenário de CPU também
ativa o roteamento adaptativo. Os parâmetros reais do controlador são mais
conservadores, conforme o [guia de operação](../deploy/scale/AUTOSCALE.md#adaptive-scaling).

### Tempo até a capacidade adicional

As seis execuções completaram a sequência de crescimento e drenagem.
O pool de lote passou de um para dois workers e voltou a um. O pool
interativo manteve um worker. Os [resumos das execuções](sql-gateway-autoscaling-results.jsonl)
registram as gerações de inventário, os motivos das decisões e o
encerramento com inventário vazio.

| Medição | 1ª execução | 2ª execução | 3ª execução | Mediana |
| --- | ---: | ---: | ---: | ---: |
| Da chegada à fila até o worker adicional ficar disponível | 1,938 s | 1,943 s | 1,936 s | **1,938 s** |
| Do início da carga de CPU até o worker adicional ficar disponível | 7,946 s | 7,947 s | 7,940 s | **7,946 s** |

Os pontos de partida são diferentes. A medição de CPU inclui a detecção
da pressão e a confirmação por pelo menos cinco segundos. Em todas as
repetições o controlador registrou uma vaga ocupada em quatro e fila zero
ao decidir crescer. As leituras de CPU coletadas durante a pressão variaram
de 99,4% a 99,8% da cota. O gerador verificou o resultado de 45 consultas
pesadas no total.

No cenário de fila, as três buscas inicialmente enfileiradas terminaram
com HTTP 200 e mediana de 1,922 s. O segundo worker permaneceu publicado
durante os cinco segundos de retenção do fluxo. Nos dois cenários, as
buscas interativas verificadas retornaram o resultado esperado.

## Reprodução

Com o binário compilado e a sessão local preparada conforme o
[guia de execução](../deploy/scale/AUTOSCALE.md), executar a partir da raiz
do repositório. O arquivo de saída recebe apenas os resumos em JSONL.

```sh
set -e
for trial in 1 2 3; do
  for scenario in stream cpu; do
    python3 -B deploy/scale/autoscale_demo.py --curral-bin bin/curral \
      --base-port 19850 --scaling-mode adaptive --scenario "$scenario"
  done
done > autoscaling.jsonl
```

## Limitações e próxima avaliação

O ensaio mede o tempo até o gateway reconhecer capacidade adicional.
Ele não mede ganho de vazão sustentável em máquinas independentes. A
pressão real exercitada foi de CPU. Memória e spill foram cobertos por
testes com sinais sintéticos. O histórico fica em memória e o controlador
gerencia um gateway por vez. A [validação multinó da M5](sql-gateway-m5.md)
continua aberta.

O [ensaio de previsão de rajadas](sql-gateway-predictive.md) compara
`warm=0`, `warm=1` e a reserva acionada por previsão. Ele mede consultas
no prazo por classe, recusas, partidas, drenagens e tempo de alocação
do worker adicional, inclusive em uma rajada omitida.
