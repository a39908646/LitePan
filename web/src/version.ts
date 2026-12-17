// 应用品牌与版本号的唯一来源。前端所有展示位置统一引用此处。
export const APP_NAME = "LitePan";
export const APP_VERSION = "v1.0.0.1";
export const APP_URL = "https://www.litepan.top";
export const GITHUB_URL = "https://github.com/Ponphil/LitePan";

// 好用斋联名主页（首页 footer 联合测评入口）。
export const COLLAB_URL = "https://haoyongzhai.com";
export const COLLAB_BADGE_TEXT = "UP主 好用斋";

// 徽标只显示主版本：`v0.5.8-Beta`、`v0.5.8-beta.1`（二开序号）、`v1.0.0.1`、
// `v1.0.0.1-dev.885b93c`（手动构建）都收敛成 `vX.Y.Z`。
// 完整串（含二开序号 / dev 标记）在管理菜单里由 APP_VERSION 原样展示。
export const APP_VERSION_BADGE = `${APP_NAME} ${(APP_VERSION.match(/^v\d+\.\d+\.\d+/) || [APP_VERSION])[0]}`;
