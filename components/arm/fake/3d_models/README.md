# Arm 3D models

The `fake` and `simulated` arms serve these GLB meshes from `Get3DModels` for the built-in arm models below. Each one is a vendor's visual mesh converted to GLB, and each model's folder holds its vendor's license, which applies to the meshes in it. Add a model here only if its meshes' license allows redistributing them in source and binary form.

| Folder | Source | License |
| ------ | ------ | ------- |
| `ur5e` | [Universal_Robots_ROS2_Description](https://github.com/UniversalRobots/Universal_Robots_ROS2_Description/tree/d2d53bb3dd80ff343852c01464474fd2aee18453/meshes/ur5e/visual) `meshes/ur5e/visual/*.dae` | BSD-3-Clause, [`ur5e/LICENSE`](ur5e/LICENSE) |
| `xarm6` | [xarm_ros2](https://github.com/xArm-Developer/xarm_ros2/tree/34f6b7667a47d8b2b934411701e85e76b6dab239/xarm_description/meshes/xarm6/visual) `xarm_description/meshes/xarm6/visual/*.stl` | BSD-3-Clause, [`xarm6/LICENSE`](xarm6/LICENSE) |
| `lite6` | [xarm_ros2](https://github.com/xArm-Developer/xarm_ros2/tree/34f6b7667a47d8b2b934411701e85e76b6dab239/xarm_description/meshes/lite6/visual) `xarm_description/meshes/lite6/visual/*.stl` | BSD-3-Clause, [`lite6/LICENSE`](lite6/LICENSE) |

Each GLB is named for the link of the kinematics file in `components/arm/kinematics` that it is drawn on:

| Folder | GLB | Source mesh |
| ------ | --- | ----------- |
| `ur5e` | `base_link`, `shoulder_link`, `upper_arm_link`, `forearm_link`, `wrist_1_link`, `wrist_2_link`, `ee_link` | `base`, `shoulder`, `upperarm`, `forearm`, `wrist1`, `wrist2`, `wrist3` |
| `xarm6`, `lite6` | `base`, `base_top`, `upper_arm`, `upper_forearm`, `lower_forearm`, `wrist_link`, `gripper_mount` | `link_base`, `link1`, `link2`, `link3`, `link4`, `link5`, `link6` |

Universal Robots' meshes for the UR20, and for its other newer arms, are "Graphical Documentation" under Universal Robots' [Terms and Conditions for use of Graphical Documentation](https://www.universal-robots.com/legal/terms-and-conditions/terms_and_conditions_for_use_of_graphical_documentation.txt), not BSD-3-Clause, so no UR20 meshes are kept here. The `ur20` arm model has kinematics and collision geometry but no 3D model.
