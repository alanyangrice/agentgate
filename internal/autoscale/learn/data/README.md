# Recorded conversations

`burstgpt.csv.gz` is taken from **BurstGPT**, a public trace of people and programs using ChatGPT and GPT-4 through Azure at a university, published by Yuxin Wang and others:

- Paper: Wang et al., "BurstGPT: A Real-World Workload Dataset to Optimize LLM Serving Systems", KDD '25, <https://doi.org/10.1145/3711896.3737413>
- Data: <https://github.com/HPMLL/BurstGPT>, release v2.0, file `BurstGPT_without_fails_3.csv` (SHA-256 `3326259f9efb11845bc5ef85fa97e6f691050b0974621c91ef22acd566c43a40`)
- Licence: Creative Commons Attribution 4.0 International, <https://creativecommons.org/licenses/by/4.0/>

**What was changed.** The published file has 4,956,058 requests over 110 days. This one keeps 47,883 of them:

- Only rows marked `Conversation log`. The other 4.7 million are calls through the API, which have no session ID, so nothing says which of them belong to one conversation.
- One session in every five, chosen by a hash of its ID. A session is kept whole or not at all.
- Of each row: the session as a number counted from zero, the second it was sent (from midnight of the trace's first day), the seconds its reply took, and the sizes of the prompt and the reply in tokens. The session IDs themselves and the model's name are left out.

To make it again from the published file:

```
go run ./cmd/scalelearn -import-burstgpt BurstGPT_without_fails_3.csv
```

A test (`TestTheStoredConversationsAreTheOnesTheResultsWereMeasuredOn`) holds the file to the counts above, because the results in `docs/autoscaling-ml.md` were measured on it.

No text of any conversation is in the trace or here. It never was published.
