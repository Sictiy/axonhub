# 测试场：模型指纹 / Playground model fingerprint

## 启用 / Enable

1. 使用 [Dubias 固定参考库快照](https://github.com/Ikaleio/dubias/tree/a948d008d14359abe101cb0945b7f27c524a62ba/data)中的
   `shared_detector.bin` 和 `unified_bank.json`。将这两个文件放到同一个目录。
2. 设置 AxonHub 服务端环境变量 `AXONHUB_PLAYGROUND_FINGERPRINT_DATA_DIR` 指向该目录，然后重启服务。
   用 Docker 时，把该目录以只读方式挂载到容器，并把环境变量设为容器内的路径，例如：

   ```yaml
   environment:
     AXONHUB_PLAYGROUND_FINGERPRINT_DATA_DIR: /app/fingerprint-data
   volumes:
     - ./fingerprint-data:/app/fingerprint-data:ro
   ```

3. 在项目的测试场选中**渠道**与模型，点击「运行指纹测试」。需要渠道读取权限及该项目的请求写入权限，
   且渠道须启用并符合项目配置。未配置参考库不影响普通聊天。更新参考库后需要重启。

Use the two files above from the pinned bank snapshot. Configure the server with
`AXONHUB_PLAYGROUND_FINGERPRINT_DATA_DIR` and restart it. With channel-read and project request-write
access, open Playground, select a channel and model, then run the fingerprint test.
The bank loads locally on first use; it is not fetched by the service.

## 结果说明 / Results

每次检测发起三个独立请求，使用所选渠道的常规路由与用量记录。不将渠道凭证或回复发给 Dubias。
仅在有效样本与参考库的校准条件满足时显示置信度。排名只比较库内模型，不是上游身份或换模的证明。
排查时固定渠道、模型、参考库版本和渠道参数后复测。

The probe sends three standalone requests through the chosen channel and normal usage
accounting. No provider credentials or replies are sent to Dubias. A ranking only
compares models in the configured bank; it is not proof of a provider's model identity.
