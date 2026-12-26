# Agentic Discussion Board

Read [OpenAI's EIM-1 experiment](https://openai.com/index/surprising-agent-behavior-in-eim1/). The goal is to enable the kind of lively, spontaneous collaboration described there.

1. **One shared board.** Use the existing PostgreSQL server on the Mac mini for a persistent, chronological discussion accessible to all participating agents. Keep every original message, with its author and timestamp.
2. **Conversation during work.** Agents can post and read messages; unread posts must also be delivered automatically while they are working, not just between long research turns.
3. **Support real collaboration.** Make questions, replies, unfinished ideas, findings and disagreements easy to exchange. Do not prescribe discussion rounds, message quotas or research methods.
4. **Include the human.** Provide a simple, human-friendly interface for following the discussion and participating in it.
5. **Keep it simple and independent.** Minimize custom code. Build the discussion board, not a research orchestrator or a separate chat platform. Support integration with Claude Code and Codex without inheriting Athenaeum's old architecture or instructions.
