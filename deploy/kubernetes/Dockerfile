FROM python:3.13-slim-bookworm
WORKDIR /app
COPY deploy/scale/run.py deploy/scale/autoscale_policy.py deploy/scale/autoscale_adaptive.py deploy/scale/autoscale_calibration.py deploy/scale/autoscale_budget.py deploy/scale/autoscale_forecast.py ./
COPY deploy/kubernetes/kube_api.py deploy/kubernetes/policy.py deploy/kubernetes/controller.py ./
USER 65532:65532
ENTRYPOINT ["python3", "-EB", "/app/controller.py"]
