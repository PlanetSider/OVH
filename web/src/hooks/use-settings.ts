import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { qk } from "@/lib/query";
import { errorMessage } from "@/components/common/LoadFailed";
import { toast } from "sonner";
import i18n from "@/i18n";
import { apiMessage } from "@/lib/api-error";

export interface SettingsConfig {
  appKey?: string;
  appSecret?: string;
  consumerKey?: string;
  endpoint?: string;
  zone?: string;
  iam?: string;
  tgToken?: string;
  tgChatId?: string;
  /** Telegram 回调地址：Telegram 把用户点按钮的动作推到这里（进） */
  /** 自定义通知地址：补货/下单结果由本程序 POST 到这里（出）。和上面那个方向相反 */
  notifyWebhookUrl?: string;
  /** 是否开启订单状态更新推送（默认开启） */
  notifyOrderUpdates?: boolean;
  /** 订单更新推送是否包含过期未付款提醒(默认关) */
  notifyOrderExpiry?: boolean;
  /** 新建抢购任务的默认重试间隔（秒）。网页弹窗 / TG /buy / 一键下单按钮都用它 */
  defaultRetryInterval?: number;
  /** 监控触发的自动下单用的重试间隔（秒）。货刚出现那一刻窗口很窄，默认比普通任务激进 */
  quickOrderRetryInterval?: number;
  /**
   * 是否显示人民币参考价："both"（默认，原币 + ≈¥）/ "off"。
   * 存在后端而不是 localStorage —— 同一份判据还要给通知（TG/飞书/webhook）用。
   */
  displayMode?: string;
  /**
   * 飞书自建应用凭据。和 notifyWebhookUrl 里的群机器人是两条完全不同的通道：
   * 群机器人只能单向发文本；自建应用能收私聊命令、发交互卡片、下单。
   */
  feishuAppId?: string;
  feishuAppSecret?: string;
  /** feishu | lark（海外租户） */
  feishuDomain?: string;
  /** 扫码者/绑定者的 open_id，只允许这个人私聊命令机器人 */
  feishuBoundOpenId?: string;
  feishuEnabled?: boolean;
  /**
   * Server酱³ 的完整推送地址（https://<uid>.push.ft07.com/send/<sendkey>.send）。
   * 协议是 title/desp/tags 表单，和 notifyWebhookUrl 的通用 JSON 不是一回事。
   */
  serverChanUrl?: string;
  /** Server酱³ 标签（官方参数 tags），多个用竖线 | 分隔；留空 = 不分类 */
  serverChanTags?: string;
  /** MeoW 推送昵称，消息发到 https://api.chuckfang.com/<昵称> */
  meowNickname?: string;
  /** MeoW 自定义分类（可选）。新版 App 按它分组筛选；最多 10 个字，留空 = 不分类 */
  meowCategory?: string;
  /**
   * 通道独立开关。undefined / true 都按「开」处理（后端 nil 同样默认开），
   * 只有显式 false 才停发；停用时保留配置，不必删掉地址。
   */
  webhookEnabled?: boolean;
  serverChanEnabled?: boolean;
  meowEnabled?: boolean;

  /**
   * 订单状态通知开关（都在「抢购参数」里）。undefined / true 都按「开」处理，
   * 只有显式 false 才不发；四条互相独立：付款校验（→ delivering）、
   * 付款交付（→ delivered）、取消、补材料（含补完后的恢复）。
   */

  /**
   * 每日定时播报。分类开关用 *bool 语义：后端缺省时按「开」处理，
   * 这里用 undefined 表示用户没动过，保存时原样传回。
   */
  taskBroadcastEnabled?: boolean;
  /** 本地时间 HH:MM（固定按北京时间解释），默认 09:00 */
  taskBroadcastTime?: string;
  taskBroadcastQueueEnabled?: boolean;
  taskBroadcastMonitorEnabled?: boolean;
  taskBroadcastVpsEnabled?: boolean;
  taskBroadcastReportEnabled?: boolean;
  /** 启动时播报一次；独立开关，默认关（频繁重启会刷屏） */
  taskBroadcastOnStartup?: boolean;
}

/** 重试间隔的合法区间与默认值，与后端 types.ClampRetryInterval 一致 */
export const RETRY_INTERVAL = {
  min: 1,
  max: 86400,
  defaultTask: 60,
  defaultQuick: 2,
} as const;

/** 读取后端 config */
export function useSettings() {
  return useQuery({
    queryKey: qk.settings.config(),
    queryFn: async () => (await api.get<SettingsConfig>("/settings")).data,
  });
}

/** 保存 config */
export function useSaveSettings() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: async (payload: SettingsConfig) => (await api.post("/settings", payload)).data,
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: qk.settings.config() });
      // TG 配置可能变了,让监控对话框下次打开重新 verify
      qc.invalidateQueries({ queryKey: ["telegram", "verify"] });
      // 通知通道体检缓存 5 分钟:保存完不失效的话,用户配好飞书后
      // 这一栏还会继续显示"未配置",看起来像保存没生效。
      qc.invalidateQueries({ queryKey: ["notify", "channels"] });
      toast.success(i18n.t("hooksMsg.settings.saved"));
    },
    onError: (e: any) => toast.error(apiMessage(e) || i18n.t("hooksMsg.settings.saveFailed")),
  });
}

/** 缓存信息 */
/** 目录缓存状态。account 与服务器列表使用同一账户,否则徽章会显示另一个账户视角的缓存年龄。 */
export function useCacheInfo(account?: string) {
  return useQuery({
    queryKey: qk.settings.cacheInfo(account),
    queryFn: async () => (await api.get("/cache/info", { params: account ? { account } : undefined })).data,
  });
}

export function useClearCache() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: async (type: "all" | "memory" | "sqlite") =>
      (await api.post("/cache/clear", { type })).data,
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: qk.settings.cacheInfo() });
      toast.success(i18n.t("hooksMsg.settings.cacheCleared"));
    },
    onError: (e: any) => toast.error(apiMessage(e) || i18n.t("hooksMsg.settings.cacheClearFailed")),
  });
}

/**
 * 长轮询收取器的运行快照。
 *
 * 注意整个对象是可能缺的(后端 poller 没初始化) —— 缺失是"没问到状态",
 * 不等于 running:false。这两件事混在一起,用户会以为轮询停了而去反复重启。
 */
export interface TelegramPollerStatus {
  running: boolean;
  /** 已确认到的 update_id,落库的,重启不会重放旧消息 */
  offset: number;
  lastError: string;
  lastPollAt?: string;
}

export interface TelegramPollerInfo {
  /** 后端**已保存**的配置里有没有 Bot Token。输入框里刚敲进去还没保存的不算 */
  hasToken: boolean;
  poller?: TelegramPollerStatus;
}

/**
 * 长轮询的运行状态。
 *
 * 这是收 Telegram 消息的唯一一条路(webhook 已经删掉了),它停了就等于
 * 一键下单、文本下单、所有命令全部失效 —— 而界面上不会有任何别的迹象。
 * 所以让它自己刷,别指望用户想起来点刷新;
 * "同一个 Token 有另一个进程也在拉"这种冲突后端只写日志,界面上只有这里看得见。
 */
export function useTelegramPoller() {
  return useQuery({
    queryKey: qk.settings.telegramPoller(),
    queryFn: async () => {
      const res = await api.get<{ success: boolean; error?: string } & TelegramPollerInfo>(
        "/telegram/poller"
      );
      if (!res.data?.success) throw new Error(res.data?.error || i18n.t("hooksMsg.settings.pollerStatusFailed"));
      return res.data as TelegramPollerInfo;
    },
    refetchInterval: 10_000,
  });
}
