# SQL Gateway — calibração automática da antecedência

**Decisão de 27/12/2026.** Manter o modo automático opcional para pools
com chegadas regulares. Para quem precisa de baixa latência desde a primeira
rajada, testar uma [reserva fixa](sql-gateway-predictive.md). O controlador
mantém a política clássica por padrão.

## O que o controlador aprende

Com `--scaling-mode predictive --forecast-lead auto`, cada pool usa
até 32 tempos entre o lançamento de um worker e a primeira confirmação
de disponibilidade pelo gateway. A partir de três partidas bem-sucedidas,
a antecedência é o p95 por posto mais próximo, acrescido de dois segundos
para a fase da sondagem e um intervalo de coleta. Uma partida que altera
o p95 afeta as próximas previsões. A janela já autorizada fica preservada.

A confiança mede a regularidade dos dois últimos períodos entre rajadas.
Uma diferença superior a 7% do período anterior impede a antecipação.
O indicador não representa uma probabilidade estatística de chegada.
Uma sequência regular pode terminar a qualquer momento.

Por padrão, cada pool dispõe de 20 segundos de antecipação em uma janela
móvel de 60 segundos. Reservar um worker novo ou reter uma sobra custa
a antecedência integral arredondada para cima. Falhas de partida e perda
de telemetria preservam o débito. O orçamento limita as decisões
especulativas. Tempo de uso, estabilização e drenagem podem prolongar a
alocação. O estado se perde ao reiniciar o controlador.

## Comparação com partidas lentas

Uma execução final de 115 s por perfil em um host Linux. A tabela traz
as medianas de latência das buscas curtas do pool de lote até o último
byte, partidas do segundo worker e seu tempo de vida na janela.

| Perfil | Rajadas 1 a 3 | Rajadas 4 e 5 | Partidas | Alocação extra |
| --- | ---: | ---: | ---: | ---: |
| Fixo de 4 s, regular | 4639,68 ms | 912,29 ms | 6 | 63,746 s |
| Automático, regular | 4633,11 ms | 4,94 ms | 5 | 63,471 s |
| Automático, irregular | 4681,00 ms | 4005,02 ms | 5 | 51,370 s |

Na quarta e quinta rajadas regulares, a antecedência calculada foi de
8,547 s em ambas. O gateway confirmou o segundo worker com
2,981 s e 3,085 s de folga. Com quatro segundos fixos, havia apenas
um worker pronto nas duas chegadas. Das 15 buscas interativas, todas
terminaram em até 100 ms. A mais lenta levou 8,345 ms. As 15 buscas
curtas de lote também retornaram HTTP 200 e o valor esperado.

No perfil regular, as duas reservas automáticas deixaram 2 s de saldo e
o orçamento bloqueou a partida para a sexta rajada omitida. O perfil
fixo iniciou um worker para essa janela vazia. Com chegadas irregulares,
o controlador recusou 3 antecipações por baixa confiança e manteve as
cinco expansões por demanda.

O orçamento teria recusado a sexta antecipação mesmo se a rajada tivesse
ocorrido. Quem precisa de cobertura contínua deve medir esse risco no
perfil de chegada real. O custo observado inclui a partida e a drenagem.
A amostra pequena e os recursos compartilhados limitam a extrapolação de
latência, custo e capacidade.

## Reprodução e controles

Seguir os [pré-requisitos locais](../deploy/scale/AUTOSCALE.md#automatic-lead-calibration)
e rodar na raiz do repositório.

```sh
python3 -B deploy/scale/autoscale_calibration_demo.py --curral-bin bin/curral \
  --base-port 19910 > calibration.jsonl
```

O ensaio executa três gateways em loopback com controladores separados,
escopos systemd por worker e o mesmo snapshot sintético de 100 mil linhas.
O programa de teste adiciona quatro segundos de espera antes de cada
processo de worker executar o binário. O controlador lê métricas a cada
250 ms. Os dois perfis regulares recebem cinco rajadas a cada 20 s e
omitem a sexta. O terceiro alterna períodos de 20 s e 22,5 s.

Cada rajada mantém um fluxo de lote ocupado por cerca de três segundos
e dispara uma busca curta de lote e uma interativa. As verificações
incluem os resultados, o estado antes da rajada, a hora real de confirmação
de disponibilidade automática e a volta ao inventário vazio.
Os [registros por perfil](sql-gateway-calibration-results.jsonl) permitem
conferir as decisões de expansão e os motivos das previsões recusadas.

A revisão independente levou a preservar a antecedência já aprovada e a
revalidar o relógio após verificações de recursos e gravação de eventos.
A integração passou nos 160 testes Python de escala, compilação com
Arrow, formatação, `go vet` com e sem Arrow, `go mod verify`,
`govulncheck` com Arrow e testes Go selecionados do cluster com detector
de corridas na variante Arrow e sem Arrow na variante padrão. O código
Go permaneceu inalterado nesta entrega. A suíte Go completa, os serviços
remotos e a [homologação multinó](sql-gateway-roadmap.md#o-que-falta-para-fechar-o-gateway-http)
ficaram fora desta rodada.
